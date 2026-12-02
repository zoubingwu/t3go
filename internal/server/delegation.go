package server

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"maps"
	"strings"

	"github.com/google/uuid"
)

func delegationChild(parent, cmd object, suffix, ts string) object {
	child := maps.Clone(parent)
	delete(child, "historyOrigin")
	delete(child, "delegatedFrom")
	for _, k := range strings.Fields("activeProviderThreadId linkedPullRequest titleRegeneration archivedAt settledOverride settledAt snoozedUntil snoozedAt pinnedAt pinOrderKey autoSettleDisabledAt guestShare lastVisitedAt deletedAt") {
		child[k] = nil
	}
	title := strings.TrimSpace(cmp.Or(rawString(cmd, "title"), rawString(cmd, "task")))
	if utf16Prefix(title, 72) != title {
		title = utf16Prefix(title, 69) + "..."
	}
	for _, k := range []string{"createdBy", "creationSource", "modelSelection", "runtimeMode", "interactionMode"} {
		child[k] = cmd[k]
	}
	maps.Copy(child, object{"id": "thread" + suffix, "title": title, "titleRenamed": false, "pullRequests": []any{},
		"providerInstanceId": asObject(cmd["modelSelection"])["instanceId"], "lineage": object{"parentThreadId": parent["id"], "relationshipToParent": "subagent", "rootThreadId": asObject(parent["lineage"])["rootThreadId"]},
		"forkedFrom": object{"type": "node", "nodeId": "node" + suffix}, "createdAt": ts, "updatedAt": ts})
	if cmd["workspaceStrategy"] != nil {
		child["worktreePath"], child["branch"] = nil, nil
	}
	return child
}

func delegationCards(tx *sql.Tx, run, child, cmd object, driver, suffix, ts string) ([]threadChange, error) {
	var turnID *string
	err := tx.QueryRow(`SELECT (SELECT provider_turn_id FROM orchestration_v2_projection_provider_turns WHERE thread_id=? AND run_attempt_id=? ORDER BY ordinal DESC LIMIT 1)`, run["threadId"], run["activeAttemptId"]).Scan(&turnID)
	if err != nil {
		return nil, err
	}
	parent, rid, node, id, provider := run["threadId"], run["id"], cmd["parentNodeId"], "node"+suffix, child["providerInstanceId"]
	n := object{
		"id": id, "threadId": parent, "runId": rid, "parentNodeId": node, "rootNodeId": run["rootNodeId"],
		"kind": "subagent", "status": "running", "countsForRun": false, "providerThreadId": nil,
		"providerTurnId": nil, "nativeItemRef": nil, "runtimeRequestId": nil, "checkpointScopeId": nil,
		"startedAt": ts, "completedAt": nil,
	}
	task := object{
		"id": id, "threadId": parent, "runId": rid, "parentNodeId": node, "origin": "app_owned",
		"createdBy": cmd["createdBy"], "driver": driver, "providerInstanceId": provider, "providerThreadId": nil,
		"childThreadId": child["id"], "nativeTaskRef": nil, "prompt": cmd["task"], "title": cmd["title"],
		"model": asObject(cmd["modelSelection"])["model"], "modelSelection": cmd["modelSelection"],
		"status": "running", "result": nil, "startedAt": ts, "completedAt": nil, "updatedAt": ts,
	}
	if wake := cmd["completionWake"]; wake != nil {
		task["completionWake"] = wake
	}
	item := object{
		"id": "turn-item" + suffix, "threadId": parent, "runId": rid, "nodeId": id,
		"providerThreadId": run["providerThreadId"], "providerTurnId": turnID, "nativeItemRef": nil,
		"parentItemId": nil, "status": "running",
		"title": cmp.Or(rawString(cmd, "title"), rawString(child, "title")), "startedAt": ts, "completedAt": nil,
		"updatedAt": ts, "type": "subagent", "subagentId": id, "origin": "app_owned", "driver": driver,
		"providerInstanceId": provider, "childThreadId": child["id"], "prompt": cmd["task"], "result": nil,
	}
	meta := changeMeta(rid, id, provider, driver)
	return []threadChange{{"node.updated", ts, n, meta, nil}, {"subagent.updated", ts, task, meta, nil}, {"turn-item.updated", ts, item, meta, nil}}, nil
}

func (s *Server) requestDelegation(ctx context.Context, cmd object, caller *mcpCaller) (object, error) {
	c := sidebarCommand{thread: rawString(cmd, "parentThreadId"), id: rawString(cmd, "commandId"), op: "delegated_task.request"}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if previous, err := c.replay(tx); err != nil || previous != nil {
		return previous, err
	}
	parent, err := threadRow(tx, c.thread)
	if err != nil {
		return nil, err
	}
	runs, err := objects(tx, "SELECT payload_json FROM orchestration_v2_projection_runs WHERE run_id=? AND thread_id=?", cmd["parentRunId"], c.thread)
	if err != nil {
		return nil, err
	}
	if len(runs) == 0 || !activeRun(runs[0]) || parent["archivedAt"] != nil || parent["deletedAt"] != nil {
		detail := fmt.Sprintf("Parent run %s is not active.", cmd["parentRunId"])
		return nil, c.failure(c.dispatchCause(detail), detail)
	}
	run := runs[0]
	if caller != nil {
		if run["providerInstanceId"] != caller.provider || parent["providerInstanceId"] != caller.provider {
			return nil, &mcpRefusal{"parent_not_active", "The calling provider no longer owns an active thread run."}
		}
		if _, _, deny := launchMcpModes(caller.queueLimits(parent), cmd); deny != nil {
			return nil, fmt.Errorf("child modes exceed the parent modes")
		}
	}
	var hasNode, stopping bool
	err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_nodes WHERE thread_id=?1 AND run_id=?2 AND node_id=?3), EXISTS(SELECT 1 FROM orchestration_v2_projection_turn_items WHERE thread_id=?1 AND run_id=?2 AND type='run_interrupt_request')", c.thread, run["id"], cmd["parentNodeId"]).Scan(&hasNode, &stopping)
	if err != nil {
		return nil, err
	}
	if stopping {
		detail := fmt.Sprintf("Parent run %s is stopping.", run["id"])
		return nil, c.failure(c.dispatchCause(detail), detail)
	}
	if !hasNode || run["rootNodeId"] == nil {
		detail := fmt.Sprintf("Parent node %s is not part of active run %s.", cmd["parentNodeId"], run["id"])
		return nil, c.failure(c.dispatchCause(detail), detail)
	}
	ts := cmp.Or(rawString(cmd, "createdAt"), now())
	suffix := ":delegated-task:" + launchIDPart(c.id)
	child := delegationChild(parent, cmd, suffix, ts)
	cc := sidebarCommand{thread: rawString(child, "id"), id: c.id, op: c.op}
	settings, err := s.runtimeSettings()
	if err != nil {
		return nil, err
	}
	driver := configuredProvider(settings, rawString(child, "providerInstanceId")).driver
	cards, err := delegationCards(tx, run, child, cmd, driver, suffix, ts)
	if err != nil {
		return nil, err
	}
	created := threadChange{"thread.created", ts, child, changeMeta(nil, nil, child["providerInstanceId"], driver), child}
	if _, err = c.applyChangeGroups(tx, []threadChangeGroup{{cc, []threadChange{created}}, {c, cards}}, ts, 0, 4); err != nil {
		return nil, err
	}
	var prep *launchWorkspace
	if strategy := asObject(cmd["workspaceStrategy"]); strategy != nil {
		p, err := projectFrom(tx, rawString(parent, "projectId"))
		if err != nil {
			return nil, err
		}
		prep = &launchWorkspace{s: s, project: rawString(parent, "projectId"), title: rawString(p, "title"), root: rawString(p, "workspaceRoot"), thread: cc.thread, command: c.id, strategy: strategy}
	}
	msg := object{
		"threadId": cc.thread, "commandId": c.id, "messageId": "message" + suffix, "text": cmd["task"],
		"createdBy": cmd["createdBy"], "creationSource": cmd["creationSource"], "senderThreadId": c.thread,
		"attachments": []any{}, "modelSelection": child["modelSelection"],
	}
	t, seq, err := s.recordTurn(tx, msg, prep)
	if err != nil {
		return nil, err
	}
	point, err := transferSourcePoint(tx, run, "turn-item"+suffix)
	if err != nil {
		return nil, err
	}
	transfer := object{
		"id":   fmt.Sprintf("context-transfer:type:subagent_spawn:source-thread:%s:target-thread:%s:%s", launchIDPart(c.thread), launchIDPart(cc.thread), uuid.NewString()),
		"type": "subagent_spawn", "sourceThreadId": c.thread, "targetThreadId": cc.thread, "sourcePoint": point,
		"basePoint": nil, "sourceProviderInstanceId": run["providerInstanceId"],
		"targetProviderInstanceId": child["providerInstanceId"], "targetRunId": t.run["id"], "status": "consumed",
		"resolution": nil, "createdBy": cmd["createdBy"], "error": nil, "createdAt": ts, "updatedAt": ts,
		"consumedAt": ts,
	}
	seq, err = cc.applyChangeBatch(tx, []threadChange{{"context-transfer.created", ts, transfer, changeMeta(t.run["id"], nil, child["providerInstanceId"], nil), nil}}, ts, seq)
	if err != nil {
		return nil, err
	}
	inserted, err := c.receipt(tx, ts, seq, nil)
	if err != nil {
		return nil, err
	}
	if !inserted {
		return nil, fmt.Errorf("command %s was already handled", c.id)
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	s.startTurn(t, rawString(cmd, "task"), prep)
	for _, key := range []string{"shell", "thread/" + c.thread, "thread/" + cc.thread} {
		s.signalStream(key, false)
	}
	return object{"sequence": seq}, nil
}
