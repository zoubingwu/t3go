package server

import (
	"database/sql"
	"errors"
	"fmt"
	"maps"
)

type metadataContinuation struct {
	server *Server
	start  object
	parent string
}

// Thread management checks the provider before command replay and receipt creation.
func (c sidebarCommand) checkContinuationTarget(s *Server) error {
	t, err := threadRow(s.exportReaders, c.thread)
	if errors.Is(err, sql.ErrNoRows) {
		detail := "No orchestration projection exists for thread " + c.thread + "."
		return c.failure(namedCause("OrchestratorProjectionError", "Failed to load orchestration projection for thread "+c.thread+".", namedCause("ProjectionStoreThreadNotFoundError", detail, nil)), detail)
	}
	if err != nil {
		return err
	}
	instance := rawString(asObject(t["modelSelection"]), "instanceId")
	if !s.launchProviderEnabled(rawString(t, "projectId"), instance) {
		detail := fmt.Sprintf("Provider instance %q is disabled for project %s.", instance, t["projectId"])
		return c.failure(namedCause("ThreadManagementProviderInstanceDisabledError", detail, nil), detail)
	}
	return nil
}

func (c sidebarCommand) planMetadata(tx *sql.Tx, thread, input object, ts string) ([]threadChange, string, error) {
	if c.continuation != nil && thread["creationSource"] == "provider" && asObject(thread["lineage"])["relationshipToParent"] == "subagent" {
		const detail = "This subagent is run by its provider and cannot take messages. Message the parent thread instead."
		return nil, "", c.failure(namedCause("OrchestratorSubagentThreadReadOnlyError", detail, nil), detail)
	}
	previousPath := thread["worktreePath"]
	kind, updated, detail, err := c.updateMetadata(tx, thread, input, ts)
	if err != nil || detail != "" {
		return nil, detail, err
	}
	batch := []threadChange{{kind, ts, updated, changeMeta(nil, nil, updated["providerInstanceId"], nil), updated}}
	if updated["worktreePath"] != previousPath {
		batch, detail, err = c.workspaceDetach(tx, updated, ts)
		if detail != "" || err != nil {
			return nil, detail, err
		}
	}
	if c.continuation == nil {
		return batch, "", nil
	}
	next := asObject(input["continuation"])
	message := object{"type": "message.dispatch", "commandId": c.id, "threadId": c.thread, "messageId": next["messageId"], "text": next["text"], "attachments": []any{}, "createdBy": "agent", "creationSource": "mcp", "dispatchMode": object{"type": "queue_after_active"}}
	q := queuedSubmission{sidebarCommand: c, input: message, shell: maps.Clone(updated)}
	q.op = "message.dispatch"
	if _, err = q.load(tx); err != nil {
		return nil, "", err
	}
	messageTime := now()
	submitted, err := q.plan(c.continuation.server, tx, messageTime)
	if err != nil {
		return nil, "", err
	}
	submitted, c.continuation.parent, err = q.withFollowup(tx, submitted, messageTime)
	if err != nil {
		return nil, "", err
	}
	return append(batch, submitted...), "", nil
}

func (c sidebarCommand) workspaceDetach(tx *sql.Tx, updated object, ts string) ([]threadChange, string, error) {
	batch := []threadChange{{"thread.metadata-updated", ts, updated, changeMeta(nil, nil, updated["providerInstanceId"], nil), updated}}
	return c.detachForSettings(tx, batch, "Workspace changed.", ts)
}
func (c sidebarCommand) detachForSettings(tx *sql.Tx, batch []threadChange, reason, ts string) ([]threadChange, string, error) {
	sessions, err := storedObjects(tx, "OrchestrationV2ProviderSessionJson", boundSessionsSQL, c.thread)
	if err != nil {
		return nil, "", c.providerReadError(err, true)
	}
	var detaches []threadChange
	for _, session := range sessions {
		if liveSession(session) {
			detaches = append(detaches, detachSession(session, reason, ts))
		}
	}
	if c.provider.server.detachingBackgroundWork(c.thread, detaches) {
		return nil, backgroundDetachRefusal, nil
	}
	batch = append(batch, detaches...)
	return batch, "", nil
}
