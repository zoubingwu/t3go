package server

import (
	"database/sql"
	"fmt"
	"maps"
)

func cancelledTask(task object, ts string) object {
	p := maps.Clone(task)
	p["status"], p["completedAt"], p["updatedAt"] = "cancelled", ts, ts
	p["completionDelivery"] = object{"state": "disposed", "observedByRunId": nil}
	return p
}

// A parent may reference the same task from more than one card.
func appTaskChanges(task object, nodes, items []object, ts string) []threadChange {
	meta := changeMeta(nil, task["id"], nil, nil)
	meta["cleanup"] = true
	changes := []threadChange{{"subagent.updated", ts, task, meta, nil}}
	if n := recordWithField(nodes, "id", task["id"]); n != nil {
		p := maps.Clone(n)
		p["status"], p["completedAt"] = task["status"], task["completedAt"]
		changes = append(changes, threadChange{"node.updated", ts, p, meta, nil})
	}
	for _, it := range items {
		if it["type"] != "subagent" || it["subagentId"] != task["id"] {
			continue
		}
		p := maps.Clone(it)
		p["status"], p["completedAt"], p["updatedAt"] = task["status"], task["completedAt"], ts
		changes = append(changes, threadChange{"turn-item.updated", ts, p, meta, nil})
	}
	return changes
}

func childOwnsTask(thread object, runs []object, task object) bool {
	fork := asObject(thread["forkedFrom"])
	return fork["type"] == "node" && fork["nodeId"] == task["id"] || recordWithField(runs, "delegatedTaskId", task["id"]) != nil
}

const taskListSQL = "SELECT payload_json FROM orchestration_v2_projection_subagents WHERE thread_id=? ORDER BY coalesce(started_at,''),subagent_id"
const taskProvidersSQL = "SELECT payload_json FROM orchestration_v2_projection_provider_threads WHERE " + taskProviderFilter + " ORDER BY coalesce(first_run_ordinal,0),provider_thread_id"
const taskRunsSQL = "SELECT payload_json FROM orchestration_v2_projection_runs WHERE thread_id=? ORDER BY ordinal"
const taskNodesSQL = "SELECT payload_json FROM orchestration_v2_projection_nodes WHERE thread_id=?"
const taskCardsSQL = "SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND type='subagent'"
const taskOrder = " ORDER BY ordinal,turn_item_id"
const nodeOrder = " ORDER BY coalesce(started_at,''),node_id"

func (c sidebarCommand) stopSubagent(tx *sql.Tx, input object, ts string) ([]threadChange, string, error) {
	// Read all four collections used by the public command, including older siblings.
	var runs, tasks, providers, turns []object
	for _, q := range []struct {
		target        *[]object
		schema, query string
	}{
		{&runs, "OrchestrationV2RunJson", taskRunsSQL},
		{&tasks, "OrchestrationV2SubagentJson", taskListSQL},
		{&providers, "OrchestrationV2ProviderThreadJson", taskProvidersSQL},
		{&turns, "OrchestrationV2ProviderTurnJson", "SELECT payload_json FROM orchestration_v2_projection_provider_turns WHERE thread_id=? ORDER BY provider_thread_id,ordinal"},
	} {
		rows, err := storedObjects(tx, q.schema, q.query, c.thread)
		if err != nil {
			return nil, "", err
		}
		*q.target = rows
	}
	task := recordWithField(tasks, "id", input["subagentId"])
	if task["origin"] == "app_owned" && task["childThreadId"] != nil && task["runId"] == input["runId"] {
		child := rawString(task, "childThreadId")
		view, err := c.readTaskChild(tx, child, false)
		if err != nil {
			return nil, "", err
		}
		if openWork(task) && view != nil && childOwnsTask(view.thread, view.runs, task) {
			return nil, "", nil
		}
		nodes, err := storedObjects(tx, "OrchestrationV2ExecutionNodeJson", taskNodesSQL+" AND NOT (kind IN ('tool_call','assistant_message','reasoning') AND status IN ('completed','interrupted','failed','cancelled','rolled_back') AND run_id IS NOT NULL)"+nodeOrder, c.thread)
		if err != nil {
			return nil, "", err
		}
		items, err := storedObjects(tx, "OrchestrationV2TurnItemJson", taskCardsSQL+" AND run_id=?"+taskOrder, c.thread, input["runId"])
		if err != nil {
			return nil, "", err
		}
		if openWork(task) {
			task = cancelledTask(task, ts)
		}
		return appTaskChanges(task, nodes, items, ts), "", nil
	}
	ref := asObject(task["nativeTaskRef"])
	if task == nil || task["runId"] != input["runId"] || task["origin"] != "provider_native" || task["driver"] != "claudeAgent" || ref["strength"] != "strong" || ref["nativeId"] == nil {
		return nil, "The requested native subagent cannot be stopped on this run.", nil
	}
	if !openWork(task) {
		return nil, "", nil
	}
	run := recordWithField(runs, "id", input["runId"])
	pt := recordWithField(providers, "id", run["providerThreadId"])
	var turn object
	for i := len(turns) - 1; i >= 0; i-- {
		if turns[i]["providerThreadId"] == pt["id"] {
			turn = turns[i]
			break
		}
	}
	if pt["providerSessionId"] == nil || turn == nil || pt["driver"] != task["driver"] || pt["providerInstanceId"] != task["providerInstanceId"] {
		return nil, "The requested native subagent has no owning provider session.", nil
	}
	task["updatedAt"] = ts
	c.control.subagent = object{"type": "provider-turn.interrupt", "providerSessionId": pt["providerSessionId"], "providerThreadId": pt["id"], "providerTurnId": turn["id"], "subagent": object{"id": task["id"], "nativeTaskId": ref["nativeId"]}}
	return []threadChange{{"subagent.updated", ts, task, changeMeta(input["runId"], task["id"], task["providerInstanceId"], nil), nil}}, "", nil
}

func (s *Server) deliverSubagentStop(thread string, request object) error {
	tx, err := s.exportReaders.BeginTx(s.ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	providers, err := storedObjects(tx, "OrchestrationV2ProviderThreadJson",
		"SELECT payload_json FROM orchestration_v2_projection_provider_threads WHERE "+taskProviderFilter+" AND provider_thread_id=?2", thread, request["providerThreadId"])
	if err != nil {
		return err
	}
	turns, err := storedObjects(tx, "OrchestrationV2ProviderTurnJson",
		"SELECT payload_json FROM orchestration_v2_projection_provider_turns WHERE thread_id=? AND provider_turn_id=?", thread, request["providerTurnId"])
	if err != nil {
		return err
	}
	if len(providers) == 0 || len(turns) == 0 || providers[0]["providerSessionId"] != request["providerSessionId"] || turns[0]["providerThreadId"] != providers[0]["id"] {
		return taskControlFailure("The recorded provider execution target is no longer valid.")
	}
	// Only Claude Agent sessions implement this operation. A stored binding alone
	// cannot confirm that its task stopped after the live session was released.

	return taskControlFailure("No live provider session can confirm this subagent's outcome.")
}

func taskControlFailure(detail string) error {
	return fmt.Errorf("OrchestrationEffectExecutionError: {\n  [cause]: ProviderTurnControlError: {\n    [cause]: Error: %s\n  }\n}", detail)
}
