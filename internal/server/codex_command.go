package server

import (
	"database/sql"
	"errors"

	"t3go/internal/codex"
)

func codexCommandItemID(native string) string {
	return "turn-item:provider:codex:native-item:" + launchIDPart(native)
}

func (t *turn) codexCommandNotification(f codex.Frame) error {
	if rawString(f.Params, "turnId") != asObject(t.providerTurn["nativeTurnRef"])["nativeId"] {
		return nil
	}
	thread := rawString(t.thread, "id")
	if f.Method == "item/commandExecution/outputDelta" {
		if native := rawString(f.Params, "itemId"); native != "" {
			t.s.appendCommandOutput(thread, codexCommandItemID(native), rawString(f.Params, "delta"))
		}
		return nil
	}
	native := asObject(f.Params["item"])
	id := rawString(native, "id")
	if id == "" {
		return nil
	}
	itemID := codexCommandItemID(id)
	nodeID := "node:provider:codex:native-item:" + launchIDPart(id)
	ts := now()
	var status string
	var completed any = ts
	switch native["status"] {
	case "inProgress":
		status = "running"
		completed = nil
	case "completed":
		status = "completed"
	case "failed":
		status = "failed"
	case "declined":
		status = "cancelled"
	default:
		return nil
	}
	tx, err := t.s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var started string
	err = tx.QueryRow("SELECT started_at FROM orchestration_v2_projection_nodes WHERE thread_id=? AND node_id=?", thread, nodeID).Scan(&started)
	if errors.Is(err, sql.ErrNoRows) {
		started = ts
	} else if err != nil {
		return err
	}
	root := t.run["rootNodeId"]
	ref := object{"driver": "codex", "nativeId": id, "strength": "strong"}
	node := object{"id": nodeID, "threadId": thread, "runId": t.id, "parentNodeId": root, "rootNodeId": root, "kind": "tool_call", "status": status, "countsForRun": false, "providerThreadId": t.run["providerThreadId"], "providerTurnId": t.providerTurn["id"], "nativeItemRef": ref, "runtimeRequestId": nil, "checkpointScopeId": nil, "startedAt": started, "completedAt": completed}
	item := object{"id": itemID, "threadId": thread, "runId": t.id, "nodeId": nodeID, "providerThreadId": t.run["providerThreadId"], "providerTurnId": t.providerTurn["id"], "nativeItemRef": ref, "parentItemId": nil, "status": status, "title": nil, "startedAt": started, "completedAt": completed, "updatedAt": ts, "type": "command_execution", "input": native["command"], "completionWake": "always"}
	if v := native["aggregatedOutput"]; v != nil {
		item["output"] = v
	}
	if v := native["exitCode"]; v != nil {
		item["exitCode"] = v
	}
	meta := changeMeta(t.id, nodeID, t.run["providerInstanceId"], "codex")
	for _, change := range []threadChange{{"node.updated", ts, node, meta, nil}, {"turn-item.updated", ts, item, meta, nil}} {
		if err := storeSystemThreadChange(tx, thread, change); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if completed != nil {
		t.s.finishCommandOutput(thread, itemID)
	}
	t.changed()
	return nil
}
