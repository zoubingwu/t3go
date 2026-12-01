package server

import (
	"context"
	"database/sql"
	"errors"
)

type threadDeletion struct {
	threadChangeGroup
	attachments []string
}

func (c sidebarCommand) planThreadDeletion(ctx context.Context, tx *sql.Tx, thread object, stamp string) (threadDeletion, error) {
	p := object{}
	if err := loadCollections(tx, c.thread, p, "runs", "attempts", "nodes", "runtimeRequests", "subagents", "providerSessions"); err != nil {
		var invalid *projectionSchemaError
		if errors.As(err, &invalid) {
			return threadDeletion{}, c.schemaFailure(invalid, true)
		}
		return threadDeletion{}, err
	}
	attachments, err := deletionAttachmentIDs(ctx, tx, c.thread)
	if err != nil {
		return threadDeletion{}, err
	}
	return threadDeletion{threadChangeGroup{c, threadDeletionChanges(thread, p, stamp)}, attachments}, nil
}

func (d threadDeletion) enqueue(tx *sql.Tx, stamp string) error {
	for _, v := range d.changes {
		if v.kind == "provider-session.detached" {
			if err := enqueueSessionDetach(tx, d.command, v.payload); err != nil {
				return err
			}
		}
	}
	for _, kind := range []string{"scheduled-tasks.cleanup", "terminal.cleanup", "preview.cleanup", "attachment.cleanup", "thread-content.purge"} {
		request := object{"type": kind}
		if kind == "attachment.cleanup" {
			if len(d.attachments) == 0 {
				continue
			}
			request["attachmentIds"] = d.attachments
		}
		if err := enqueueLocalEffect(tx, d.command, kind, request, "", stamp); err != nil {
			return err
		}
	}
	return nil
}

// Side chats allocate their own event and effect IDs. All events share the parent's receipt.
func (c sidebarCommand) writeThreadDeletions(tx *sql.Tx, plans []threadDeletion, stamp string, seq int64, cancel bool) (object, error) {
	count := 0
	groups := make([]threadChangeGroup, 0, len(plans))
	var kind string
	for _, p := range plans {
		count += len(p.changes)
		groups = append(groups, p.threadChangeGroup)
		kind = p.changes[len(p.changes)-1].kind
	}
	seq, err := c.applyChangeGroups(tx, groups, stamp, seq, count)
	if err != nil {
		return nil, err
	}
	for _, p := range plans {
		if err = p.enqueue(tx, stamp); err != nil {
			return nil, c.writeFailure("outbox", kind, err, count)
		}
	}
	if err = c.accept(tx, stamp, seq, kind, count); err != nil {
		return nil, err
	}
	if cancel && count > 0 {
		_, err = tx.Exec(`UPDATE orchestration_v2_effect_outbox SET status='cancelled',lease_owner=NULL,updated_at=?,completed_at=?,last_error='Thread deleted.'
 WHERE thread_id=? AND status IN ('pending','running') AND effect_type IN ('provider-runtime.continue','thread-title.generate')`, stamp, stamp, c.thread)
		if err != nil {
			return nil, c.writeFailure("cancel-unsettled", kind, err, count)
		}
	}
	return object{"sequence": seq}, nil
}

func (c sidebarCommand) readDeletionThread(tx *sql.Tx, id string, root bool) (object, error) {
	rows, err := storedObjects(tx, "OrchestrationV2AppThreadJson", "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id=?", id)
	var invalid *projectionSchemaError
	if errors.As(err, &invalid) {
		detail := invalid.detail()
		message := "Failed to read orchestration projection for thread " + id + "."
		cause := namedCause("ProjectionStoreReadError", message, namedCause("SchemaError", detail, nil))
		if root {
			cause = namedCause("ProjectionStoreReadError", message, cause)
		}
		return nil, c.failure(threadProjectionCause(c.thread, cause), detail)
	}
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return rows[0], nil
}

func (c sidebarCommand) deletionSideChats(tx *sql.Tx) ([]object, error) {
	p := object{}
	if err := loadCollections(tx, c.thread, p, "contextTransfers"); err != nil {
		var invalid *projectionSchemaError
		if errors.As(err, &invalid) {
			return nil, c.schemaFailure(invalid, true)
		}
		return nil, err
	}
	var chats []object
	for _, transfer := range p["contextTransfers"].([]object) {
		if transfer["type"] != "fork" || transfer["sourceThreadId"] != c.thread {
			continue
		}
		id := rawString(transfer, "targetThreadId")
		child, err := c.readDeletionThread(tx, id, false)
		if err != nil {
			return nil, err
		}
		if child == nil {
			continue
		}
		if child["deletedAt"] == nil && asObject(child["lineage"])["sideChat"] == true {
			chats = append(chats, child)
		}
	}
	return chats, nil
}

func (s *Server) deleteThread(input object) (object, error) {
	c := s.prepareSidebarCommand(input, nil)
	lock := s.lockQueue(c.thread)
	defer lock.Unlock()
	if err := s.ensureLegacyTranscript(c.thread); err != nil {
		return nil, err
	}
	// The immediate writer transaction keeps membership, usage, and all child projections stable.
	tx, err := s.db.BeginTx(s.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	root, err := c.readDeletionThread(tx, c.thread, true)
	if err != nil {
		return nil, err
	}
	var chats []object
	if root != nil {
		chats, err = c.deletionSideChats(tx)
	}
	if err != nil {
		return nil, err
	}
	if replay, err := c.replay(tx); err != nil || replay != nil {
		return replay, err
	}
	seq, err := threadSequence(tx, c.thread)
	if err != nil {
		return nil, err
	}
	stamp := now()
	if root == nil {
		detail := "No orchestration projection exists for thread " + c.thread + "."
		cause := threadProjectionCause(c.thread, namedCause("ProjectionStoreThreadNotFoundError", detail, nil))
		return c.reject(tx, stamp, seq, cause, detail)
	}
	plans, err := s.planPublicDeletion(tx, c, root, chats, input["onlyIfUnused"] == true, stamp)
	if err != nil {
		var failure *rpcFailure
		if errors.As(err, &failure) {
			return c.reject(tx, stamp, seq, asObject(failure.value["cause"]), rawString(failure.value, "detail"))
		}
		return nil, err
	}
	result, err := c.writeThreadDeletions(tx, plans, stamp, seq, true)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	if len(plans) > 0 {
		s.wakeEffects()
		s.signalStream("shell", false)
		for _, p := range plans {
			s.signalStream("thread/"+p.command.thread, false)
		}
	}
	return result, nil
}

func (s *Server) planPublicDeletion(tx *sql.Tx, c sidebarCommand, root object, chats []object, onlyUnused bool, stamp string) ([]threadDeletion, error) {
	if onlyUnused {
		usage := object{}
		if err := loadCollections(tx, c.thread, usage, "runs", "messages"); err != nil {
			var invalid *projectionSchemaError
			if errors.As(err, &invalid) {
				return nil, c.schemaFailure(invalid, true)
			}
			return nil, err
		}
		if len(usage["runs"].([]object)) > 0 || len(usage["messages"].([]object)) > 0 {
			return nil, nil
		}
	}
	var plans []threadDeletion
	for i, t := range append([]object{root}, chats...) {
		owner := c
		if i > 0 {
			owner.thread = rawString(t, "id")
			owner.id += ":side-chat:" + owner.thread
		}
		p, err := owner.planThreadDeletion(s.ctx, tx, t, stamp)
		if err != nil {
			return nil, err
		}
		plans = append(plans, p)
	}
	return plans, nil
}
