package server

import (
	"database/sql"
	"maps"
	"strings"
)

func followupParent(thread, input object) string {
	lineage := asObject(thread["lineage"])
	parent := rawString(lineage, "parentThreadId")
	if parent == "" || lineage["relationshipToParent"] != "subagent" || asObject(thread["forkedFrom"])["type"] != "node" || input["scheduledTaskId"] != nil || input["restartContinuationOfRunId"] != nil {
		return ""
	}
	if len(arrayField(input, "attachments")) == 0 && strings.EqualFold(strings.Trim(rawString(input, "text"), jsWhitespace), "/compact") {
		return ""
	}
	if notice := asObject(input["notification"]); notice != nil {
		if asObject(notice["source"])["kind"] == "monitor" && notice["outcome"] == "updated" {
			return ""
		}
		return parent
	}
	if input["createdBy"] == "user" || input["usageLimitContinuationOfRunId"] != nil || input["creationSource"] == "mcp" && (input["senderThreadId"] == nil || input["senderThreadId"] == parent) {
		return parent
	}
	return ""
}

// A new attempt in a finished app-owned child can owe a new result to its parent.
func followupChanges(tx *sql.Tx, parent string, child, input, run object, ts string) ([]threadChange, error) {
	if run["delegatedTaskId"] != nil {
		return nil, nil
	}
	tasks, err := storedObjects(tx, "OrchestrationV2SubagentJson", `SELECT payload_json FROM orchestration_v2_projection_subagents
 WHERE thread_id=? AND child_thread_id=? AND subagent_id=? AND origin='app_owned'`, parent, child["id"], asObject(child["forkedFrom"])["nodeId"])
	if err != nil || len(tasks) == 0 || tasks[0]["result"] == nil {
		return nil, err
	}
	if input["notification"] != nil {
		open, err := storedObjects(tx, "OrchestrationV2SubagentJson", `SELECT payload_json FROM orchestration_v2_projection_subagents
 WHERE thread_id=?1 AND child_thread_id=?2 AND origin='app_owned' AND json_extract(payload_json,'$.cancelledRunId') IS NULL AND json_extract(payload_json,'$.result') IS NULL
 AND subagent_id=(SELECT json_extract(payload_json,'$.delegatedTaskId') FROM orchestration_v2_projection_runs WHERE thread_id=?2 AND run_id<>?3 AND json_extract(payload_json,'$.delegatedTaskId') IS NOT NULL ORDER BY ordinal DESC LIMIT 1)`, parent, child["id"], run["id"])
		if err != nil {
			return nil, err
		}
		if len(open) != 0 {
			return []threadChange{bindChildTask(run, open[0]["id"], ts)}, nil
		}
	}
	owners, err := storedObjects(tx, "OrchestrationV2RunJson", `SELECT payload_json FROM orchestration_v2_projection_runs WHERE thread_id=? AND status<>'queued'
 AND (status<>'cancelled' OR json_extract(payload_json,'$.startedAt') IS NOT NULL)
 ORDER BY status IN ('preparing','starting','running','waiting') DESC,
 CASE WHEN status NOT IN ('preparing','starting','running','waiting') THEN coalesce(julianday(completed_at),1e90) END DESC, ordinal DESC LIMIT 1`, parent)
	if err != nil || len(owners) == 0 || owners[0]["rootNodeId"] == nil {
		return nil, err
	}
	owner := owners[0]
	var turnID *string
	err = tx.QueryRow(`SELECT coalesce(
 (SELECT provider_turn_id FROM orchestration_v2_projection_provider_turns WHERE thread_id=?1 AND node_id=?2 AND run_attempt_id=?3 ORDER BY ordinal DESC LIMIT 1),
 (SELECT t.provider_turn_id FROM orchestration_v2_projection_run_attempts a JOIN orchestration_v2_projection_provider_turns t ON a.provider_turn_id=t.provider_turn_id WHERE a.thread_id=?1 AND a.attempt_id=?3))`, parent, owner["rootNodeId"], owner["activeAttemptId"]).Scan(&turnID)
	if err != nil {
		return nil, err
	}
	driver := rawString(run, "providerInstanceId")
	if err := tx.QueryRow(`SELECT coalesce((SELECT driver FROM orchestration_v2_projection_provider_threads WHERE provider_thread_id=?),?)`, run["providerThreadId"], driver).Scan(&driver); err != nil {
		return nil, err
	}
	suffix := ":delegated-task:" + launchIDPart(rawString(input, "commandId"))
	id := "node" + suffix
	status := "running"
	if run["status"] == "queued" {
		status = "pending"
		if run["queueHeld"] == true {
			status = "idle"
		}
	}
	task := maps.Clone(tasks[0])
	maps.Copy(task, object{
		"id": id, "runId": owner["id"], "parentNodeId": owner["rootNodeId"], "createdBy": input["createdBy"],
		"driver": driver, "providerInstanceId": run["providerInstanceId"], "providerThreadId": run["providerThreadId"],
		"model": asObject(run["modelSelection"])["model"], "modelSelection": run["modelSelection"],
		"prompt": input["text"], "title": child["title"], "completionWake": "always",
		"completionDelivery": object{"state": "pending", "observedByRunId": nil},
		"status":             status, "result": nil, "startedAt": ts, "completedAt": nil, "updatedAt": ts,
	})
	delete(task, "progress")
	delete(task, "cancelledRunId")
	node := object{
		"id": id, "threadId": parent, "runId": owner["id"], "parentNodeId": owner["rootNodeId"],
		"rootNodeId": owner["rootNodeId"], "kind": "subagent", "status": status, "countsForRun": false,
		"providerThreadId": run["providerThreadId"], "providerTurnId": nil, "nativeItemRef": nil,
		"runtimeRequestId": nil, "checkpointScopeId": nil, "startedAt": ts, "completedAt": nil,
	}
	item := object{
		"id": "turn-item" + suffix, "threadId": parent, "runId": owner["id"], "nodeId": id,
		"providerThreadId": owner["providerThreadId"], "providerTurnId": turnID, "nativeItemRef": nil,
		"parentItemId": nil, "status": status, "title": child["title"], "startedAt": ts, "completedAt": nil,
		"updatedAt": ts, "type": "subagent", "subagentId": id, "origin": "app_owned", "driver": driver,
		"providerInstanceId": run["providerInstanceId"], "childThreadId": child["id"], "prompt": input["text"], "result": nil,
	}
	var changes []threadChange
	if cohort := asObject(owner["delegatedCompletion"]); cohort["disposition"] == "stopped" {
		cohort["disposition"], cohort["reopenedAfterStop"] = "open", true
		changes = append(changes, threadChange{"run.updated", ts, owner, changeMeta(owner["id"], owner["rootNodeId"], owner["providerInstanceId"], nil), nil})
	}
	meta := changeMeta(owner["id"], id, nil, nil)
	return append(changes, bindChildTask(run, id, ts),
		threadChange{"node.updated", ts, node, meta, nil},
		threadChange{"subagent.updated", ts, task, meta, nil},
		threadChange{"turn-item.updated", ts, item, meta, nil},
	), nil
}

func bindChildTask(run object, task any, ts string) threadChange {
	bound := maps.Clone(run)
	bound["delegatedTaskId"] = task
	return threadChange{"run.updated", ts, bound, changeMeta(run["id"], nil, nil, nil), nil}
}
