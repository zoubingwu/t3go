package server

import (
	"database/sql"
	"errors"
)

func (c sidebarCommand) readCascadeThread(tx *sql.Tx, id string, root bool) (object, error) {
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

func (c sidebarCommand) liveSideChats(tx *sql.Tx) ([]object, error) {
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
		child, err := c.readCascadeThread(tx, id, false)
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

func (s *Server) dispatchThreadCascade(input object, caller *queueCaller) (object, error) {
	c := s.prepareSidebarCommand(input, caller)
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
	root, err := c.readCascadeThread(tx, c.thread, true)
	if err != nil {
		return nil, err
	}
	var chats []object
	if root != nil {
		chats, err = c.liveSideChats(tx)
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
	if caller != nil {
		if err := caller.permit(root, true); err != nil {
			return nil, err
		}
	}
	var plans []threadLifecyclePlan
	switch c.op {
	case "thread.unarchive":
		plans, err = c.planUnarchive(root, chats, stamp)
	case "thread.archive":
		plans, err = c.planArchive(tx, root, chats, stamp)
	default:
		plans, err = s.planPublicDeletion(tx, c, root, chats, input["onlyIfUnused"] == true, stamp)
	}
	if err != nil {
		var failure *rpcFailure
		if errors.As(err, &failure) {
			return c.reject(tx, stamp, seq, asObject(failure.value["cause"]), rawString(failure.value, "detail"))
		}
		return nil, err
	}
	result, err := c.writeLifecyclePlans(tx, plans, stamp, seq, c.op == "thread.delete")
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	if len(plans) > 0 {
		if c.op == "thread.archive" {
			s.settlement.wakeFull()
		} else if c.op == "thread.delete" {
			s.requestStorageRetention()
		}
		s.wakeEffects()
		s.signalStream("shell", false)
		for _, p := range plans {
			s.signalStream("thread/"+p.command.thread, false)
		}
	}
	return result, nil
}

func (c sidebarCommand) forSideChat(thread string) sidebarCommand {
	c.thread = thread
	c.id += ":side-chat:" + thread
	return c
}

func (c sidebarCommand) planUnarchive(root object, chats []object, stamp string) ([]threadLifecyclePlan, error) {
	if root["deletedAt"] != nil || root["archivedAt"] == nil {
		reason := "Thread " + c.thread + " is not archived."
		if root["deletedAt"] != nil {
			reason = "Thread " + c.thread + " is deleted."
		}
		return nil, c.failure(c.dispatchCause(reason), reason)
	}
	parentTime, _ := legacyTime(rawString(root, "archivedAt"))
	restore := func(owner sidebarCommand, t object) threadLifecyclePlan {
		t["archivedAt"], t["updatedAt"] = nil, stamp
		change := threadChange{"thread.unarchived", stamp, t, changeMeta(nil, nil, t["providerInstanceId"], nil), t}
		return threadLifecyclePlan{threadChangeGroup: threadChangeGroup{owner, []threadChange{change}}}
	}
	plans := []threadLifecyclePlan{restore(c, root)}
	for _, t := range chats {
		if at, ok := legacyTime(rawString(t, "archivedAt")); ok && at >= parentTime {
			plans = append(plans, restore(c.forSideChat(rawString(t, "id")), t))
		}
	}
	return plans, nil
}

type threadLifecyclePlan struct {
	threadChangeGroup
	attachments []string
}

// Side chats allocate their own event and effect IDs. All events share the parent's receipt.
func (c sidebarCommand) writeLifecyclePlans(tx *sql.Tx, plans []threadLifecyclePlan, stamp string, seq int64, cancel bool) (object, error) {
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
		switch p.command.op {
		case "thread.delete":
			err = p.enqueueDeletion(tx, stamp)
		case "thread.archive":
			err = p.enqueueArchive(tx, stamp)
		}
		if err != nil {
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
