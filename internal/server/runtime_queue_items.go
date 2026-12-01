package server

import "database/sql"

func rewindQueuePrompts(tx *sql.Tx, id, ts string, runs []object) ([]threadChange, error) {
	if len(runs) == 0 {
		return nil, nil
	}
	var changes []threadChange
	retryMessages := map[any]bool{}
	for _, r := range runs {
		r["startedAt"] = nil
		retryMessages[r["userMessageId"]] = true
		attempts, err := storedObjects(tx, "OrchestrationV2RunAttemptJson", `SELECT payload_json FROM orchestration_v2_projection_run_attempts WHERE thread_id=? AND attempt_id=? AND status='running'`, id, r["activeAttemptId"])
		if err != nil {
			return nil, err
		}
		for _, a := range attempts {
			a["status"], a["startedAt"] = "pending", nil
			changes = append(changes, threadChange{"run-attempt.updated", ts, a, changeMeta(r["id"], a["rootNodeId"], r["providerInstanceId"], nil), nil})
		}
		nodes, err := storedObjects(tx, "OrchestrationV2ExecutionNodeJson", `SELECT payload_json FROM orchestration_v2_projection_nodes WHERE thread_id=? AND node_id=? AND status='running'`, id, r["rootNodeId"])
		if err != nil {
			return nil, err
		}
		for _, n := range nodes {
			n["status"], n["startedAt"] = "pending", nil
			changes = append(changes, threadChange{"node.updated", ts, n, changeMeta(r["id"], n["id"], r["providerInstanceId"], nil), nil})
		}
	}
	items, err := storedObjects(tx, "OrchestrationV2TurnItemJson", `SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND type='user_message' AND run_id IN (SELECT value FROM json_each(?)) ORDER BY ordinal,turn_item_id`, id, jsonValue(cohortIDs(runs, "id")))
	if err != nil {
		return nil, err
	}
	for _, item := range items {
		if !retryMessages[item["messageId"]] {
			continue
		}
		item["inputIntent"], item["status"], item["startedAt"], item["completedAt"], item["updatedAt"] = "queued_turn", "pending", nil, nil, ts
		changes = append(changes, threadChange{"turn-item.updated", ts, item, changeMeta(item["runId"], nil, nil, nil), nil})
	}
	return changes, nil
}

func cancelLostRun(tx *sql.Tx, id, ts string, r object, protected []string) ([]threadChange, error) {
	r["status"], r["queuePosition"], r["completedAt"] = "cancelled", nil, ts
	meta := func(node any) object { return changeMeta(r["id"], node, r["providerInstanceId"], nil) }
	changes := []threadChange{{"run.updated", ts, r, meta(nil), nil}}
	// Requests that can be answered with a message, and delegated work owned by a child, survive the loss of this run.
	const requestNodes = `SELECT value FROM json_each(?3) WHERE value IS NOT NULL`
	const protectedNodes = requestNodes + `
 UNION SELECT subagent_id FROM orchestration_v2_projection_subagents WHERE thread_id=?1 AND origin='app_owned' AND status IN ('pending','starting','running','waiting')
 AND (run_id IN (SELECT run_id FROM orchestration_v2_projection_runs WHERE thread_id=?1 AND status IN ('queued','preparing','starting','running','waiting'))
 OR subagent_id IN (SELECT json_extract(payload_json,'$.subagentId') FROM orchestration_v2_projection_turn_items WHERE thread_id=?1 AND type='subagent' AND status IN ('pending','running','waiting')))
 AND (json_extract(payload_json,'$.childThreadId') IS NOT NULL OR json_type(payload_json,'$.remoteChild') IS 'object')
 UNION SELECT json_extract(payload_json,'$.subagentId') FROM orchestration_v2_projection_turn_items WHERE thread_id=?1 AND type='subagent' AND status IN ('pending','running','waiting') AND json_extract(payload_json,'$.subagentId') IS NOT NULL
 AND json_extract(payload_json,'$.origin')='app_owned' AND (json_extract(payload_json,'$.childThreadId') IS NOT NULL OR json_type(payload_json,'$.remoteChild') IS 'object')`
	for _, part := range []struct{ kind, schema, node, query string }{
		{"run-attempt.updated", "OrchestrationV2RunAttemptJson", "rootNodeId", `SELECT payload_json FROM orchestration_v2_projection_run_attempts WHERE thread_id=?1 AND run_id=?2 AND status IN ('pending','running') ORDER BY attempt_ordinal`},
		{"node.updated", "OrchestrationV2ExecutionNodeJson", "id", `SELECT payload_json FROM orchestration_v2_projection_nodes WHERE thread_id=?1 AND run_id=?2 AND status IN ('pending','running','waiting') AND node_id NOT IN (` + protectedNodes + `) ORDER BY coalesce(started_at,''),node_id`},
		{"provider-turn.updated", "OrchestrationV2ProviderTurnJson", "nodeId", `SELECT payload_json FROM orchestration_v2_projection_provider_turns WHERE thread_id=?1 AND run_attempt_id IN (SELECT attempt_id FROM orchestration_v2_projection_run_attempts WHERE thread_id=?1 AND run_id=?2) AND status IN ('pending','running') ORDER BY provider_thread_id,ordinal`},
		{"message.updated", "OrchestrationV2ConversationMessageJson", "nodeId", `SELECT payload_json FROM orchestration_v2_projection_messages WHERE thread_id=?1 AND run_id=?2 AND streaming=1 ORDER BY created_at,message_id`},
		{"turn-item.updated", "OrchestrationV2TurnItemJson", "nodeId", `SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE thread_id=?1 AND run_id=?2 AND status IN ('pending','running','waiting')
 AND type NOT IN ('link_request','feedback_request') AND (node_id IS NULL OR node_id NOT IN (` + requestNodes + `))
 AND NOT(type='user_message' AND status='pending' AND coalesce(json_extract(payload_json,'$.inputIntent'),'') IN ('steer','promoted_queued_to_steer'))
 AND NOT(type='subagent' AND json_extract(payload_json,'$.origin')='app_owned' AND (json_extract(payload_json,'$.childThreadId') IS NOT NULL OR json_type(payload_json,'$.remoteChild') IS 'object'))
 ORDER BY ordinal,turn_item_id`},
	} {
		args := []any{id, r["id"]}
		if part.kind == "node.updated" || part.kind == "turn-item.updated" {
			args = append(args, jsonValue(protected))
		}
		rows, err := storedObjects(tx, part.schema, part.query, args...)
		if err != nil {
			return nil, err
		}
		for _, p := range rows {
			if part.kind != "message.updated" {
				p["status"], p["completedAt"] = "cancelled", ts
			}
			if part.kind == "message.updated" || part.kind == "turn-item.updated" {
				p["updatedAt"] = ts
				if _, ok := p["streaming"]; ok {
					p["streaming"] = false
				}
			}
			if p["type"] == "secret_request" && p["secretStatus"] == "pending" {
				p["secretStatus"] = "cancelled"
			}
			changes = append(changes, threadChange{part.kind, ts, p, meta(p[part.node]), nil})
		}
	}
	return changes, nil
}

func recoveryNotice(r object, ts, trigger string) threadChange {
	action, title := "restarted", "Server restarted"
	if trigger == "shutdown" {
		action, title = "shut down", "Server shut down"
	}
	item := object{
		"id":   "turn-item:run:" + launchIDPart(rawString(r, "id")) + ":signal:server-recovery",
		"type": "system_notice", "threadId": r["threadId"], "runId": r["id"], "nodeId": r["rootNodeId"],
		"providerThreadId": r["providerThreadId"], "providerTurnId": nil, "nativeItemRef": nil, "parentItemId": nil,
		"ordinal": 0, "status": "completed", "title": title, "startedAt": ts, "completedAt": ts, "updatedAt": ts,
		"message": "Cancelled because the server " + action + " before the provider work completed.",
	}
	return threadChange{"turn-item.updated", ts, item, changeMeta(r["id"], r["rootNodeId"], r["providerInstanceId"], nil), nil}
}
