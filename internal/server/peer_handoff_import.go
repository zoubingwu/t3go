package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"time"
)

func (s *Server) mcpImportThread(ctx context.Context, caller mcpCaller, args object) object {
	if caller.Peer != 1 {
		return mcpToolFailure("capability_denied", "Only a linked environment moving a thread here can import one.")
	}
	_, limits, deny := s.mcpLinkCaller(ctx, caller, true)
	if deny != nil {
		return mcpQueueError(deny)
	}
	mode, interaction, failure := launchMcpModes(limits, args)
	if failure != nil {
		return failure
	}
	var messages []cliMessage
	for _, v := range arrayField(args, "messages") {
		m := asObject(v)
		at := rawString(m, "createdAt")
		stamp, err := time.Parse(time.RFC3339Nano, at)
		if err != nil {
			return mcpToolFailure("invalid_request", "Every message needs a createdAt that is a date.")
		}
		messages = append(messages, cliMessage{role: rawString(m, "role"), text: rawString(m, "text"), at: stamp.UTC().Format("2006-01-02T15:04:05.000Z")})
	}
	projectID := rawString(args, "projectId")
	project, err := projectFrom(s.exportReaders, projectID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && project["deletedAt"] != nil {
		return mcpToolFailure("invalid_request", "The project was not found.")
	}
	if err != nil {
		return mcpQueueError(err)
	}
	root := rawString(project, "workspaceRoot")
	path := rawString(args, "worktreePath")
	if path != "" {
		if args["bundle"] != nil {
			return mcpToolFailure("invalid_request", "A bundle lands in a new worktree; omit worktreePath.")
		}
		if !filepath.IsAbs(path) || !registeredWorktree(root, workspaceRoot(path)) {
			return mcpToolFailure("invalid_request", "The worktree does not belong to the project.")
		}
	}
	model := asObject(args["modelSelection"])
	if fail := s.checkLaunchModel(model, nil, mode); fail != nil {
		return fail
	}
	source := asObject(args["source"])
	hash := sha256.Sum256([]byte(rawString(source, "environmentId") + "\n" + rawString(source, "threadId") + "\n" + rawString(source, "handoffId")))
	id := fmt.Sprintf("thread:import:%x", hash[:16])
	created, fail := s.receiveHandoff(ctx, id, root, projectID, mode, interaction, caller, args, limits, model, messages)
	if fail != nil {
		return fail
	}
	var run any
	if args["continuationPrompt"] != nil {
		mid := id + ":continue"
		cmd := object{"type": "message.dispatch", "commandId": "command:thread-import:" + id + ":continue", "threadId": id, "messageId": mid, "text": args["continuationPrompt"], "attachments": []any{}, "modelSelection": model, "linkedSender": object{"environmentId": source["environmentId"], "threadId": source["threadId"], "title": args["title"]}, "dispatchMode": object{"type": "start_immediately"}, "createdBy": "agent", "creationSource": "mcp"}
		_, _ = s.beginTurnAs(cmd, &limits)
		var rid string
		if s.exportReaders.QueryRowContext(ctx, "SELECT run_id FROM orchestration_v2_projection_runs WHERE thread_id=? AND json_extract(payload_json,'$.userMessageId')=? LIMIT 1", id, mid).Scan(&rid) == nil {
			run = rid
		}
	}
	return mcpToolResult(orderedIdentityJSON(object{"threadId": id, "projectId": projectID, "created": created, "runId": run}, "threadId", "projectId", "created", "runId"))
}
func (s *Server) receiveHandoff(ctx context.Context, id, root, projectID, mode, interaction string, caller mcpCaller, args object, limits queueCaller, model object, messages []cliMessage) (bool, object) {
	lock := s.lockQueue(id)
	defer lock.Unlock()
	previous, err := threadRow(s.exportReaders, id)
	if err == nil {
		if previous["projectId"] != projectID {
			return false, mcpToolFailure("invalid_request", "This handoff was already imported into another project ("+rawString(previous, "projectId")+").")
		}
		if asObject(previous["linkOrigin"])["sessionId"] != caller.ID {
			return false, mcpToolFailure("invalid_request", "This handoff was already imported over another link.")
		}
		return false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, mcpQueueError(err)
	}
	branch, path := args["branch"], args["worktreePath"]
	var undo func()
	if bundle := asObject(args["bundle"]); bundle != nil {
		var err error
		path, branch, undo, err = s.receiveHandoffBundle(ctx, root, rawString(asObject(args["source"]), "handoffId"), caller, bundle)
		if err != nil {
			return false, mcpToolFailure("invalid_request", err.Error())
		}
	}
	if undo != nil {
		defer func() {
			if undo != nil {
				undo()
			}
		}()
	}
	ts := now()
	t := object{"createdBy": "agent", "creationSource": "mcp", "id": id, "projectId": projectID, "title": args["title"], "providerInstanceId": model["instanceId"], "modelSelection": model, "runtimeMode": mode, "interactionMode": interaction, "branch": branch, "worktreePath": path, "linkedPullRequest": nil, "branchPullRequest": nil, "activeProviderThreadId": nil, "historyOrigin": "v1_import", "linkOrigin": limits.link, "lineage": object{"rootThreadId": id, "parentThreadId": nil, "relationshipToParent": nil}, "forkedFrom": nil, "createdAt": ts, "updatedAt": ts, "archivedAt": nil, "settledOverride": nil, "settledAt": nil, "unsettledAt": nil, "snoozedUntil": nil, "snoozedAt": nil, "pinnedAt": nil, "pinOrderKey": nil, "activeOrderKey": nil, "lastVisitedAt": nil, "deletedAt": nil}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, mcpQueueError(err)
	}
	defer tx.Rollback()
	item, write, storeItem, err := startImportedHistory(tx, id, "thread-import:v1:", t)
	if err == nil {
		err = writeImportedMessages(tx, id, messages, item, write, storeItem)
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		return false, mcpQueueError(err)
	}
	undo = nil
	s.notify("thread/" + id)
	s.notify("shell")
	return true, nil
}
