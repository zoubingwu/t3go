package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"time"

	"t3go/internal/codex"
)

func (t *turn) toolItemID(native string) string {
	return "turn-item:provider:" + t.driver + ":native-item:" + launchIDPart(native)
}

func (t *turn) codexToolNotification(f codex.Frame) error {
	if rawString(f.Params, "turnId") != asObject(t.providerTurn["nativeTurnRef"])["nativeId"] {
		return nil
	}
	thread := rawString(t.thread, "id")
	if f.Method == "item/commandExecution/outputDelta" {
		if native := rawString(f.Params, "itemId"); native != "" {
			t.s.appendCommandOutput(thread, t.toolItemID(native), rawString(f.Params, "delta"))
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
	status := rawString(native, "status")
	switch native["type"] {
	case "fileChange":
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
	case "webSearch":
		details = codexSearchDetails(native)
		status = "inProgress"
		if f.Method == "item/completed" {
			status = "completed"
		}
	case "commandExecution":
		details = object{"type": "command_execution", "input": native["command"], "completionWake": "always"}
		if v := native["aggregatedOutput"]; v != nil {
			details["output"] = v
		}
		if v := native["exitCode"]; v != nil {
			details["exitCode"] = v
		}
	}
	switch status {
	case "inProgress":
		status = "running"
	case "declined":
		status = "cancelled"
	case "completed", "failed":
	default:
		return nil
	}
	return t.projectTool(id, status, details, startedAt)
}

func (t *turn) projectTool(id, status string, details object, startedAt string) error {
	return t.projectNativeTool(id, id, status, details, startedAt)
}

func (t *turn) projectNativeTool(key, id, status string, details object, startedAt string) error {
	thread := rawString(t.thread, "id")
	itemID := t.toolItemID(key)
	nodeID := "node:provider:" + t.driver + ":native-item:" + launchIDPart(key)
	ts := now()
	var completed any = ts
	nodeStatus := status
	if status == "pending" {
		nodeStatus = "running"
	}
	if nodeStatus == "running" || nodeStatus == "waiting" {
		completed = nil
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
	ref := object{"driver": t.driver, "nativeId": id, "strength": "strong"}
	node := object{"id": nodeID, "threadId": thread, "runId": t.id, "parentNodeId": root, "rootNodeId": root, "kind": "tool_call", "status": nodeStatus, "countsForRun": false, "providerThreadId": t.run["providerThreadId"], "providerTurnId": t.providerTurn["id"], "nativeItemRef": ref, "runtimeRequestId": nil, "checkpointScopeId": nil, "startedAt": started, "completedAt": completed}
	item := object{"id": itemID, "threadId": thread, "runId": t.id, "nodeId": nodeID, "providerThreadId": t.run["providerThreadId"], "providerTurnId": t.providerTurn["id"], "nativeItemRef": ref, "parentItemId": nil, "status": status, "title": nil, "startedAt": started, "completedAt": completed, "updatedAt": ts}
	maps.Copy(item, details)
	if err := t.saveTool(tx, node, item, ts); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if completed != nil && details["type"] == "command_execution" {
		t.s.finishCommandOutput(thread, itemID)
	}
	t.changed()
	return nil
}

func (t *turn) saveTool(tx *sql.Tx, node, item object, ts string) error {
	meta := changeMeta(t.id, node["id"], t.run["providerInstanceId"], t.driver)
	for _, change := range []threadChange{{"node.updated", ts, node, meta, nil}, {"turn-item.updated", ts, item, meta, nil}} {
		if err := storeSystemThreadChange(tx, rawString(t.thread, "id"), change); err != nil {
			return err
		}
	}
	return nil
}

// Some tools never receive item/completed. Only commands can survive a successful turn.
func (t *turn) endOpenCodexTools(status string) error {
	tx, err := t.s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	commands, err := t.settleOpenTools(tx, status, now())
	if err != nil || commands == nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	for _, id := range commands {
		t.s.finishCommandOutput(rawString(t.thread, "id"), id)
	}
	t.changed()
	return nil
}

func (t *turn) settleOpenTools(tx *sql.Tx, status, ts string) ([]string, error) {
	predicate := "n.kind='tool_call'"
	if t.driver == "codex" {
		predicate = "i.type='web_search'"
		if status == "interrupted" || status == "failed" {
			predicate = "i.type IN ('web_search','command_execution')"
		}
	}
	rows, err := tx.Query(`SELECT n.payload_json,i.payload_json FROM orchestration_v2_projection_turn_items i
 JOIN orchestration_v2_projection_nodes n ON n.thread_id=i.thread_id AND n.node_id=i.node_id
 WHERE i.thread_id=? AND i.run_id=? AND n.provider_turn_id=? AND (`+predicate+`)
 AND i.status IN ('pending','running','waiting') AND n.status IN ('running','waiting') ORDER BY CASE WHEN i.type='command_execution' THEN 0 ELSE 1 END,i.ordinal`, t.thread["id"], t.id, t.providerTurn["id"])
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var active []struct{ node, item object }
	for rows.Next() {
		var node, item []byte
		var command struct{ node, item object }
		if err := rows.Scan(&node, &item); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(node, &command.node); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(item, &command.item); err != nil {
			return nil, err
		}
		active = append(active, command)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(active) == 0 {
		return nil, nil
	}
	if status == "completed" {
		status = "failed"
		if t.driver == "codex" {
			status = "cancelled"
		}
	}
	commands := make([]string, 0, len(active))
	for _, c := range active {
		for _, p := range []object{c.node, c.item} {
			p["status"], p["completedAt"] = status, ts
		}
		c.item["updatedAt"] = ts
		delete(c.item, "completionWake")
		if err := t.saveTool(tx, c.node, c.item, ts); err != nil {
			return nil, err
		}
		if c.item["type"] == "command_execution" {
			commands = append(commands, rawString(c.item, "id"))
		}
	}
	return commands, nil
}

func codexSearchDetails(item object) object {
	result := object{"type": "web_search"}
	action := asObject(item["action"])
	var values []any
	switch action["type"] {
	case "search":
		values = append(values, arrayField(action, "queries")...)
		values = append(values, action["query"])
	case "openPage":
		values = append(values, action["url"])
	case "findInPage":
		values = append(values, action["pattern"], action["url"])
	}
	seen := make(map[string]bool)
	var patterns []string
	for _, value := range append(values, item["query"]) {
		s, _ := value.(string)
		s = strings.Trim(s, jsWhitespace)
		if s != "" && !seen[s] {
			patterns = append(patterns, s)
			seen[s] = true
		}
	}
	if len(patterns) > 0 {
		result["patterns"] = patterns
	}
	return result
}
