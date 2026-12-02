package server

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

func (s *Server) mcpCreateThreads(ctx context.Context, caller mcpCaller, args object) object {
	parent, limits, refusal := s.mcpLinkCaller(ctx, caller, false)
	if refusal != nil {
		return mcpQueueError(refusal)
	}
	run, _, err := s.mcpInterruptRuns(ctx, caller.thread, rawString(parent, "activeRunId"))
	if err != nil {
		return mcpQueueError(err)
	}
	if run["rootNodeId"] == nil || run["providerInstanceId"] != caller.provider || !caller.liveThread(parent) {
		return mcpToolFailure("parent_not_active", "Thread creation requires an active run owned by this MCP provider session.")
	}
	key := rawString(args, "clientRequestId")
	if key == "" {
		key = uuid.NewString()
	}
	created := []any{}
	for i, request := range providerRows(args["threads"]) {
		result, failed := s.createMcpThread(caller, parent, run, limits, request, key, i)
		if failed != nil {
			return failed
		}
		created = append(created, result)
	}
	return delegationResult("create_threads", object{"threads": created})
}

func batchThreadTitle(parent string, request object, index int) string {
	title := cmp.Or(strings.Trim(rawString(request, "title"), jsWhitespace), strings.Trim(rawString(request, "prompt"), jsWhitespace))
	if title == "" {
		return fmt.Sprintf("%s thread %d", parent, index+1)
	}
	if jsLength(title) > 80 {
		return utf16Prefix(title, 77) + "..."
	}
	return title
}

func (s *Server) createMcpThread(caller mcpCaller, parent, parentRun object, limits queueCaller, request object, key string, index int) (object, object) {
	namespace := ":mcp:" + launchIDPart(caller.namespace) + ":"
	suffix := launchIDPart(key) + ":" + strconv.Itoa(index)
	id := "thread" + namespace + suffix
	commandID := func(op string) string { return "command" + namespace + op + ":" + suffix }
	lock := s.lockQueue(id)
	defer lock.Unlock()

	receipt, err := s.launchReceipt(commandID("create-thread"))
	if err != nil {
		return nil, mcpQueueError(err)
	}
	var thread, model object
	if receipt.status == "accepted" {
		thread, err = threadRow(s.exportReaders, id)
		if err != nil {
			return nil, mcpQueueError(err)
		}
		model = asObject(thread["modelSelection"])
	} else {
		var failure object
		model, failure = s.mcpChildModel(parent, asObject(request["target"]), limits.mode)
		if failure != nil {
			return nil, failure
		}
	}
	mode, interaction, failure := launchMcpModes(limits, request)
	if failure != nil {
		return nil, failure
	}
	instance := rawString(model, "instanceId")
	if thread == nil && !s.launchProviderEnabled(rawString(parent, "projectId"), instance) {
		return nil, mcpToolFailure("invalid_request", fmt.Sprintf("Provider instance %q is disabled for project %s.", instance, parent["projectId"]))
	}
	claim := object{"type": "thread.create", "threadId": id, "commandId": commandID("create-thread"), "title": batchThreadTitle(rawString(parent, "title"), request, index),
		"createdBy": "agent", "creationSource": "mcp", "projectId": parent["projectId"], "branch": parent["branch"], "worktreePath": parent["worktreePath"],
		"runtimeMode": mode, "interactionMode": interaction, "modelSelection": model,
		"_mcpLaunchOrigin": &mcpLaunchOrigin{titleRenamed: strings.Trim(rawString(request, "title"), jsWhitespace) != "", link: asObject(parent["linkOrigin"])},
	}
	if failed := s.startCreatedThread(claim, thread != nil, caller, rawString(request, "prompt"), "message"+namespace+suffix, commandID("dispatch-thread"), index); failed != nil {
		return nil, failed
	}

	thread, err = threadRow(s.exportReaders, id)
	if err != nil {
		return nil, mcpQueueError(err)
	}
	var rid *string
	status := "idle"
	err = s.exportReaders.QueryRow("SELECT run_id,status FROM orchestration_v2_projection_runs WHERE thread_id=? ORDER BY ordinal DESC LIMIT 1", id).Scan(&rid, &status)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, mcpQueueError(err)
	}
	var runID any
	if rid != nil {
		runID = *rid
	}
	if err := s.recordCreatedThread(commandID("record-created-thread"), parentRun, thread, runID); err != nil {
		return nil, mcpToolFailure("orchestration_error", fmt.Sprintf("Unable to record thread %d in the parent timeline: %s", index+1, err))
	}
	model = asObject(thread["modelSelection"])
	return object{"threadId": id, "link": s.mcpThreadLink(caller, id, rawString(thread, "title")), "runId": runID, "status": status,
		"title": thread["title"], "createdBy": thread["createdBy"], "creationSource": thread["creationSource"], "model": model["model"], "providerInstanceId": model["instanceId"]}, nil
}

func (s *Server) startCreatedThread(claim object, replay bool, caller mcpCaller, prompt, messageID, dispatchID string, index int) object {
	var err error
	action := "create"
	if prompt != "" {
		message := object{"type": "message.dispatch", "messageId": messageID, "threadId": claim["threadId"], "text": prompt, "attachments": []any{},
			"senderThreadId": caller.thread, "createdBy": "agent", "creationSource": "mcp", "dispatchMode": object{"type": "start_immediately"}}
		if !replay {
			message["commandId"] = claim["commandId"]
			_, err = s.beginWorkspaceTurn(message, nil, claim, nil, nil)
		} else {
			var sent bool
			err = s.exportReaders.QueryRow("SELECT EXISTS(SELECT 1 FROM orchestration_events WHERE stream_id=? AND command_id=? AND event_type='run.created')", claim["threadId"], claim["commandId"]).Scan(&sent)
			if err == nil && !sent {
				_, limits, refused := s.mcpLinkCaller(s.ctx, caller, true)
				if refused != nil {
					return mcpQueueError(refused)
				}
				action = "start"
				message["commandId"], message["modelSelection"] = dispatchID, claim["modelSelection"]
				_, err = s.beginWorkspaceTurn(message, nil, nil, nil, &limits)
			}
		}
	} else if !replay {
		_, err = s.commitThreadCommand(claim)
	}
	if err != nil {
		return mcpToolFailure("orchestration_error", fmt.Sprintf("Unable to %s thread %d: %s", action, index+1, err))
	}

	return nil
}

func (s *Server) recordCreatedThread(command string, parentRun, target object, targetRun any) error {
	c := sidebarCommand{id: command, thread: rawString(parentRun, "threadId"), op: "thread.created.record"}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if receipt, err := c.replay(tx); err != nil || receipt != nil {
		return err
	}
	var providerTurn *string
	err = tx.QueryRow(`SELECT (SELECT provider_turn_id FROM orchestration_v2_projection_provider_turns WHERE thread_id=? AND run_attempt_id=? AND node_id=? ORDER BY ordinal DESC LIMIT 1)`, c.thread, parentRun["activeAttemptId"], parentRun["rootNodeId"]).Scan(&providerTurn)
	if err != nil {
		return err
	}
	ts := now()
	model := asObject(target["modelSelection"])
	item := object{"id": "turn-item:created-thread:" + launchIDPart(command), "threadId": c.thread, "runId": parentRun["id"], "nodeId": parentRun["rootNodeId"],
		"providerThreadId": parentRun["providerThreadId"], "providerTurnId": providerTurn, "nativeItemRef": nil, "parentItemId": nil,
		"type": "thread_created", "status": "completed", "title": target["title"], "startedAt": ts, "updatedAt": ts, "completedAt": ts,
		"targetThreadId": target["id"], "targetRunId": targetRun, "targetProviderInstanceId": model["instanceId"], "targetModel": model["model"]}
	if err = positionUpdatedItem(tx, c.thread, item); err != nil {
		return err
	}
	meta := changeMeta(parentRun["id"], parentRun["rootNodeId"], parentRun["providerInstanceId"], nil)
	_, err = c.commitChanges(tx, []threadChange{{"turn-item.updated", ts, item, meta, nil}}, ts, 0)
	if err == nil {
		s.notify("thread/" + c.thread)
		s.notify("shell")
	}
	return err
}
