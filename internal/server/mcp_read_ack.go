package server

import (
	"database/sql"
	"encoding/json"
	"slices"
)

type readPageItem struct {
	SourceThreadID, ItemID, MessageID, RunID, Type string
	Text                                           *string
	TextTruncated                                  bool
}

func readPageTasks(tx *sql.Tx, caller mcpCaller, child object, items []json.RawMessage, offset bool) ([]string, error) {
	lineage := asObject(child["lineage"])
	if caller.thread == "" || lineage["parentThreadId"] != caller.thread || lineage["relationshipToParent"] != "subagent" {
		return nil, nil
	}
	childID := rawString(child, "id")
	runsOnPage := map[string]bool{}
	var complete []readPageItem
	for _, item := range items {
		var entry readPageItem
		if err := json.Unmarshal(item, &entry); err != nil {
			return nil, err
		}
		if entry.SourceThreadID == childID {
			runsOnPage[entry.RunID] = true
			if entry.Text != nil && !entry.TextTruncated && (!offset || *entry.Text != "") {
				complete = append(complete, entry)
			}
		}
	}
	if len(complete) == 0 {
		return nil, nil
	}
	runs, err := storedObjects(tx, "OrchestrationV2RunJson", taskRunsSQL, childID)
	if err != nil {
		return nil, err
	}
	fork := asObject(child["forkedFrom"])
	var ids []string
	for _, r := range runs {
		if !runsOnPage[rawString(r, "id")] {
			continue
		}
		id := rawString(r, "delegatedTaskId")
		if id == "" && fork["type"] == "node" {
			id = rawString(fork, "nodeId")
		}
		if id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	tasks, err := storedObjects(tx, "OrchestrationV2SubagentJson", `SELECT payload_json FROM orchestration_v2_projection_subagents
 WHERE thread_id=? AND child_thread_id=? AND origin='app_owned' AND subagent_id IN (SELECT value FROM json_each(?)) ORDER BY coalesce(started_at,''),subagent_id`, caller.thread, childID, jsonValue(ids))
	if err != nil || len(tasks) == 0 {
		return nil, err
	}
	transfers, err := storedObjects(tx, "OrchestrationV2ContextTransferJson", `SELECT payload_json FROM orchestration_v2_projection_context_transfers WHERE
 (source_thread_id=?1 AND target_thread_id=?2 AND type='subagent_spawn') OR
 (source_thread_id=?2 AND target_thread_id=?1 AND type='subagent_result') ORDER BY rowid`, caller.thread, childID)
	if err != nil {
		return nil, err
	}
	var observed []string
	for _, task := range tasks {
		state := asObject(task["completionDelivery"])["state"]
		if state == "acknowledged" || state == "disposed" {
			continue
		}
		run, original := transferredResultRun(task, runs, transfers)
		if !terminalTaskOutcome(run["status"]) {
			continue
		}
		seen, err := resultOnPage(tx, childID, run, complete)
		if err != nil {
			return nil, err
		}
		if !seen {
			continue
		}
		terminal, err := taskResultReady(tx, task, original)
		if err != nil {
			return nil, err
		}
		if terminal {
			observed = append(observed, rawString(task, "id"))
		}
	}
	return observed, nil
}

func transferredResultRun(task object, runs, transfers []object) (object, object) {
	original := recordWithField(runs, "delegatedTaskId", task["id"])
	if original == nil {
		spawn := recordWithField(transfers, "type", "subagent_spawn")
		if spawn != nil {
			original = recordWithField(runs, "id", spawn["targetRunId"])
		} else if len(runs) > 0 {
			original = runs[0]
		}
	}
	for _, t := range transfers {
		if t["type"] != "subagent_result" {
			continue
		}
		id := asObject(t["sourcePoint"])["runId"]
		if id == nil && original["delegatedTaskId"] == nil {
			return original, original
		}
		r := recordWithField(runs, "id", id)
		if r != nil && (r["id"] == original["id"] || r["delegatedTaskId"] == task["id"] || r["delegatedTaskId"] == nil && original["delegatedTaskId"] == nil) {
			return r, original
		}
	}
	return nil, original
}

func terminalTaskOutcome(status any) bool {
	switch status {
	case "completed", "cancelled", "interrupted", "rolled_back", "failed":
		return true
	}
	return false
}

func resultOnPage(tx *sql.Tx, child string, run object, page []readPageItem) (bool, error) {
	prefix := "turn-item:run:" + launchIDPart(rawString(run, "id")) + ":signal:"
	var item, message, notice string
	err := tx.QueryRow(`WITH last_item AS (
 SELECT turn_item_id,json_extract(payload_json,'$.messageId') mid FROM orchestration_v2_projection_turn_items
 WHERE thread_id=?1 AND run_id=?2 AND type='assistant_message' AND length(trim(json_extract(payload_json,'$.text'),?6))>0
 ORDER BY ordinal DESC LIMIT 1),
 failure AS (SELECT turn_item_id FROM orchestration_v2_projection_turn_items WHERE thread_id=?1 AND run_id=?2 AND type='error' AND ?3='failed' ORDER BY ordinal DESC LIMIT 1)
 SELECT coalesce((SELECT turn_item_id FROM failure),(SELECT turn_item_id FROM last_item),''),
 CASE WHEN EXISTS(SELECT 1 FROM failure) THEN '' ELSE coalesce((SELECT message_id FROM orchestration_v2_projection_messages
 WHERE thread_id=?1 AND run_id=?2 AND role='assistant' AND length(trim(json_extract(payload_json,'$.text'),?6))>0
 ORDER BY message_id=(SELECT mid FROM last_item) DESC,updated_at DESC,created_at DESC,message_id LIMIT 1),(SELECT mid FROM last_item),'') END,
 coalesce((SELECT turn_item_id FROM orchestration_v2_projection_turn_items WHERE thread_id=?1 AND run_id=?2 AND type IN ('system_notice','run_interrupt_result')
 AND turn_item_id IN (?4,?5) ORDER BY ordinal,turn_item_id LIMIT 1),'')`, child, run["id"], run["status"], prefix+"provider-stop-reason", prefix+"interrupt-result", jsWhitespace).Scan(&item, &message, &notice)
	if err != nil {
		return false, err
	}
	report := false
	for _, e := range page {
		if e.ItemID == item || message != "" && e.Type == "assistant_message" && e.MessageID == message {
			report = true
		}
		if e.ItemID == notice {
			notice = ""
		}
	}
	return report && notice == "", nil
}

func taskResultReady(tx *sql.Tx, task, original object) (bool, error) {
	if task["result"] != nil {
		return terminalTaskOutcome(task["status"]) || terminalTaskOutcome(original["status"]), nil
	}
	// Untagged legacy children share the thread's work. Tagged follow-ups only
	// wait for their own runs, including later runs delivering nested task results.
	var ready bool
	err := tx.QueryRow(`WITH RECURSIVE owned(id) AS (
 SELECT run_id FROM orchestration_v2_projection_runs WHERE thread_id=?1 AND (?2 IS NULL OR json_extract(payload_json,'$.delegatedTaskId')=?2)
 UNION SELECT m.run_id FROM owned o JOIN orchestration_v2_projection_messages m ON json_extract(m.payload_json,'$.delegatedCompletion.parentRunId')=o.id
 JOIN orchestration_v2_projection_runs r ON r.run_id=m.run_id WHERE m.thread_id=?1 AND r.thread_id=?1 AND json_extract(r.payload_json,'$.delegatedTaskId') IS NULL)
, work AS (
 SELECT r.*,json_extract(r.payload_json,'$.startedAt') started,
        coalesce(json_extract(r.payload_json,'$.queueHeld'),0) held
 FROM orchestration_v2_projection_runs r JOIN owned ON owned.id=r.run_id
 WHERE ?2 IS NOT NULL OR (r.status<>'rolled_back' AND NOT EXISTS(
 SELECT 1 FROM orchestration_v2_projection_messages m WHERE m.thread_id=?1 AND m.run_id=r.run_id
 AND json_extract(m.payload_json,'$.notification.source.kind')='monitor' AND json_extract(m.payload_json,'$.notification.outcome')='updated'))),
 result AS (
 SELECT run_id,ordinal,completed_at FROM work WHERE
 (?2 IS NOT NULL OR started IS NOT NULL OR ordinal=1) AND
 status IN ('completed','cancelled','failed','interrupted','rolled_back')
 ORDER BY CASE WHEN ?2 IS NOT NULL AND status='cancelled' AND started IS NULL AND json_type(payload_json,'$.restartContinuationOfRunId') IS NULL THEN 1 ELSE 0 END,
 CASE WHEN ?2 IS NULL THEN coalesce(julianday(completed_at),1e10) END DESC,ordinal DESC LIMIT 1)
 SELECT EXISTS(SELECT 1 FROM result) AND NOT EXISTS(SELECT 1 FROM work
 WHERE status IN ('preparing','starting','running','waiting') OR (status='queued' AND (NOT held OR
 (?2 IS NULL AND EXISTS(SELECT 1 FROM orchestration_v2_projection_messages m WHERE m.thread_id=?1 AND m.run_id=work.run_id AND json_extract(m.payload_json,'$.createdBy')='user' AND json_type(m.payload_json,'$.notification') IS NULL)))))
 AND NOT EXISTS(SELECT 1 FROM orchestration_v2_projection_subagents WHERE thread_id=?1 AND (?2 IS NULL OR run_id IN owned)
 AND (status IN ('pending','running','waiting') OR (status<>'idle' AND completion_delivery_state IN ('claimed','pending'))))
 AND NOT EXISTS(SELECT 1 FROM orchestration_v2_projection_provider_threads p,json_each(p.payload_json,'$.pendingBackgroundTasks') b
 WHERE p.thread_id=?1 AND (?2 IS NULL OR json_extract(b.value,'$.runId') IN owned) AND
 (json_extract(b.value,'$.awaited') OR json_extract(b.value,'$.kind') IN ('subagent','background_task')))
 AND NOT EXISTS(SELECT 1 FROM orchestration_v2_projection_runs r JOIN owned ON r.run_id=owned.id JOIN result
 JOIN orchestration_v2_effect_outbox e ON e.effect_id='effect:restart-continuation:'||r.run_id
 WHERE e.status IN ('pending','running') AND (r.run_id=result.run_id OR
 (coalesce(julianday(r.completed_at),1e10),r.ordinal)>(coalesce(julianday(result.completed_at),1e10),result.ordinal)))`, task["childThreadId"], original["delegatedTaskId"]).Scan(&ready)
	return ready, err
}
