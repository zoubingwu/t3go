package server

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/google/uuid"
)

func handoffRefusal(t object) string {
	if t["archivedAt"] != nil {
		return "Unarchive the thread to move it."
	}
	if origin := effectiveLinkOrigin(t); origin != nil && origin["access"] != "full-access" {
		return "This thread arrived over a limited link. Its user here makes it a normal thread before it can move on."
	}
	switch state := rawString(asObject(t["handoff"]), "state"); state {
	case "pending", "departing", "departed":
		return "This thread's move is already " + state + "."
	}
	return ""
}

func (s *Server) mcpProposeHandoff(ctx context.Context, caller mcpCaller, args object) object {
	if caller.thread == "" {
		return mcpToolFailure("thread_credential_required", "Only an agent running in a T3 thread can ask to move it.")
	}
	env := rawString(args, "environmentId")
	link, _ := s.usablePeer(ctx, env)
	lock := s.lockQueue(caller.thread)
	defer lock.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return mcpQueueError(err)
	}
	defer tx.Rollback()
	t, err := threadRow(tx, caller.thread)
	if err != nil {
		return mcpQueueError(err)
	}
	if reason := handoffRefusal(t); reason != "" {
		return mcpToolFailure("invalid_request", reason)
	}
	runs, err := storedObjects(tx, "OrchestrationV2RunJson", `SELECT payload_json FROM orchestration_v2_projection_runs WHERE thread_id=? AND status IN ('starting','preparing','running','waiting') ORDER BY ordinal DESC LIMIT 1`, caller.thread)
	if err != nil {
		return mcpQueueError(err)
	}
	if len(runs) == 0 || runs[0]["rootNodeId"] == nil || runs[0]["providerInstanceId"] != caller.provider {
		return mcpToolFailure("invalid_request", "Asking to move a thread requires an active run of that thread's own agent.")
	}
	r := runs[0]
	var turn *string
	err = tx.QueryRow(`SELECT provider_turn_id FROM orchestration_v2_projection_provider_turns WHERE thread_id=? AND run_attempt_id=? ORDER BY ordinal DESC LIMIT 1`, caller.thread, r["activeAttemptId"]).Scan(&turn)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return mcpQueueError(err)
	}
	id := "turn-item:handoff-request:" + strings.ReplaceAll(uuid.NewString(), "-", "")
	ts := now()
	card := object{"id": id, "threadId": caller.thread, "runId": r["id"], "nodeId": r["rootNodeId"], "providerThreadId": r["providerThreadId"], "providerTurnId": turn, "nativeItemRef": nil, "parentItemId": nil, "type": "handoff_request", "status": "waiting", "title": "Move this thread", "startedAt": ts, "completedAt": nil, "updatedAt": ts, "handoffStatus": "pending"}
	if env != "" {
		card["environmentId"] = env
		if args["projectId"] != nil {
			card["projectId"] = args["projectId"]
		}
	}
	if args["continuationPrompt"] != nil {
		card["continuationPrompt"] = args["continuationPrompt"]
	}
	suffix := ""
	if link != nil {
		card["label"] = link.Label
		suffix = " to " + link.Label
	}
	old, err := storedObjects(tx, "OrchestrationV2TurnItemJson", `SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND type='handoff_request' AND json_extract(payload_json,'$.handoffStatus')='pending'`, caller.thread)
	if err != nil {
		return mcpQueueError(err)
	}
	changes := make([]threadChange, 0, len(old)+1)
	for _, o := range old {
		o["handoffStatus"], o["status"], o["updatedAt"], o["completedAt"] = "declined", "cancelled", ts, ts
		changes = append(changes, threadChange{"turn-item.updated", ts, o, changeMeta(o["runId"], o["nodeId"], caller.provider, nil), nil})
	}
	changes = append(changes, threadChange{"turn-item.updated", ts, card, changeMeta(r["id"], r["rootNodeId"], caller.provider, nil), nil})
	cmd := sidebarCommand{id: "handoff-request:" + id + ":pending", thread: caller.thread, op: "handoff_request.record"}
	seq, err := threadSequence(tx, caller.thread)
	if err == nil {
		_, err = cmd.commitChanges(tx, changes, ts, seq)
	}
	if err != nil {
		return mcpQueueError(err)
	}
	s.notify("thread/" + caller.thread)
	s.notify("shell")
	return mcpToolResult(orderedIdentityJSON(object{"state": "proposed", "environmentId": card["environmentId"], "label": card["label"], "message": "The user was asked to confirm the move" + suffix + " in a card. End your turn: the thread moves if they accept and stays here if they decline. Do not ask again."}, "state", "environmentId", "label", "message"))
}
