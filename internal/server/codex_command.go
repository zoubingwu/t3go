package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"time"

	"t3go/internal/codex"
)

func codexToolItemID(native string) string {
	return "turn-item:provider:codex:native-item:" + launchIDPart(native)
}

func (t *turn) codexToolNotification(f codex.Frame) error {
	if rawString(f.Params, "turnId") != asObject(t.providerTurn["nativeTurnRef"])["nativeId"] {
		return nil
	}
	thread := rawString(t.thread, "id")
	if f.Method == "item/commandExecution/outputDelta" {
		if native := rawString(f.Params, "itemId"); native != "" {
			t.s.appendCommandOutput(thread, codexToolItemID(native), rawString(f.Params, "delta"))
		}
		return nil
	}
	native := asObject(f.Params["item"])
	id := rawString(native, "id")
	if id == "" {
		return nil
	}
	var details object
	startedAt := ""
	if ms, ok := f.Params["startedAtMs"].(float64); f.Method == "item/started" && ok {
		startedAt = iso(time.UnixMilli(int64(ms)))
	}
	if native["type"] == "fileChange" {
		if f.Method == "item/started" {
			if t.fileChangeStarts == nil {
				t.fileChangeStarts = make(map[string]string)
			}
			if _, ok := t.fileChangeStarts[id]; !ok {
				t.fileChangeStarts[id] = startedAt
			}
			return nil
		}
		startedAt = t.fileChangeStarts[id]
		delete(t.fileChangeStarts, id)
		details = codexFileChangeDetails(native)
		if details == nil {
			return nil
		}
	} else {
		details = object{"type": "command_execution", "input": native["command"], "completionWake": "always"}
		if v := native["aggregatedOutput"]; v != nil {
			details["output"] = v
		}
		if v := native["exitCode"]; v != nil {
			details["exitCode"] = v
		}
	}
	return t.projectCodexTool(native, details, startedAt)
}

func (t *turn) projectCodexTool(native, details object, startedAt string) error {
	thread := rawString(t.thread, "id")
	id := rawString(native, "id")
	itemID := codexToolItemID(id)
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
	if err := t.checkStart(tx); err != nil {
		if errors.Is(err, errDeletedTurn) || errors.Is(err, errTurnInterrupted) {
			return nil
		}
		return err
	}
	var started string
	err = tx.QueryRow("SELECT started_at FROM orchestration_v2_projection_nodes WHERE thread_id=? AND node_id=?", thread, nodeID).Scan(&started)
	if errors.Is(err, sql.ErrNoRows) {
		started = ts
		if startedAt != "" {
			started = startedAt
		}
	} else if err != nil {
		return err
	}
	root := t.run["rootNodeId"]
	ref := object{"driver": "codex", "nativeId": id, "strength": "strong"}
	node := object{"id": nodeID, "threadId": thread, "runId": t.id, "parentNodeId": root, "rootNodeId": root, "kind": "tool_call", "status": status, "countsForRun": false, "providerThreadId": t.run["providerThreadId"], "providerTurnId": t.providerTurn["id"], "nativeItemRef": ref, "runtimeRequestId": nil, "checkpointScopeId": nil, "startedAt": started, "completedAt": completed}
	item := object{"id": itemID, "threadId": thread, "runId": t.id, "nodeId": nodeID, "providerThreadId": t.run["providerThreadId"], "providerTurnId": t.providerTurn["id"], "nativeItemRef": ref, "parentItemId": nil, "status": status, "title": nil, "startedAt": started, "completedAt": completed, "updatedAt": ts}
	maps.Copy(item, details)
	if err := t.saveCodexTool(tx, node, item, ts); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if completed != nil && native["type"] == "commandExecution" {
		t.s.finishCommandOutput(thread, itemID)
	}
	t.changed()
	return nil
}

func (t *turn) saveCodexTool(tx *sql.Tx, node, item object, ts string) error {
	meta := changeMeta(t.id, node["id"], t.run["providerInstanceId"], "codex")
	for _, change := range []threadChange{{"node.updated", ts, node, meta, nil}, {"turn-item.updated", ts, item, meta, nil}} {
		if err := storeSystemThreadChange(tx, rawString(t.thread, "id"), change); err != nil {
			return err
		}
	}
	return nil
}

// A failed or interrupted native turn may never send item/completed for its open commands.
func (t *turn) endOpenCodexCommands(status string) error {
	tx, err := t.s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT n.payload_json,i.payload_json FROM orchestration_v2_projection_turn_items i
 JOIN orchestration_v2_projection_nodes n ON n.thread_id=i.thread_id AND n.node_id=i.node_id
 WHERE i.thread_id=? AND i.run_id=? AND n.provider_turn_id=? AND i.type='command_execution'
 AND i.status='running' AND n.status='running' ORDER BY i.ordinal`, t.thread["id"], t.id, t.providerTurn["id"])
	if err != nil {
		return err
	}
	defer rows.Close()
	var active []struct{ node, item object }
	for rows.Next() {
		var node, item []byte
		var command struct{ node, item object }
		if err := rows.Scan(&node, &item); err != nil {
			return err
		}
		if err := json.Unmarshal(node, &command.node); err != nil {
			return err
		}
		if err := json.Unmarshal(item, &command.item); err != nil {
			return err
		}
		active = append(active, command)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(active) == 0 {
		return nil
	}
	ts := now()
	for _, c := range active {
		for _, p := range []object{c.node, c.item} {
			p["status"], p["completedAt"] = status, ts
		}
		c.item["updatedAt"] = ts
		delete(c.item, "completionWake")
		if err := t.saveCodexTool(tx, c.node, c.item, ts); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, c := range active {
		t.s.finishCommandOutput(rawString(t.thread, "id"), rawString(c.item, "id"))
	}
	t.changed()
	return nil
}
