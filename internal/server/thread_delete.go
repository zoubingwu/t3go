package server

import (
	"context"
	"database/sql"
	"errors"
)

func (c sidebarCommand) planThreadDeletion(ctx context.Context, tx *sql.Tx, thread object, stamp string) (threadLifecyclePlan, error) {
	p := object{}
	if err := loadCollections(tx, c.thread, p, "runs", "attempts", "nodes", "runtimeRequests", "subagents", "providerSessions"); err != nil {
		var invalid *projectionSchemaError
		if errors.As(err, &invalid) {
			return threadLifecyclePlan{}, c.schemaFailure(invalid, true)
		}
		return threadLifecyclePlan{}, err
	}
	attachments, err := deletionAttachmentIDs(ctx, tx, c.thread)
	if err != nil {
		return threadLifecyclePlan{}, err
	}
	return threadLifecyclePlan{threadChangeGroup{c, threadDeletionChanges(thread, p, stamp)}, attachments}, nil
}

func (d threadLifecyclePlan) enqueueDeletion(tx *sql.Tx, stamp string) error {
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

func (s *Server) planPublicDeletion(tx *sql.Tx, c sidebarCommand, root object, chats []object, onlyUnused bool, stamp string) ([]threadLifecyclePlan, error) {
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
	var plans []threadLifecyclePlan
	for i, t := range append([]object{root}, chats...) {
		owner := c
		if i > 0 {
			owner = c.forSideChat(rawString(t, "id"))
		}
		p, err := owner.planThreadDeletion(s.ctx, tx, t, stamp)
		if err != nil {
			return nil, err
		}
		plans = append(plans, p)
	}
	return plans, nil
}
