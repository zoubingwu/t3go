package server

import "database/sql"

func queuedExecution(tx *sql.Tx, id string, run object) (*preparedRun, object, error) {
	execution := &preparedRun{}
	var provider object
	for _, part := range []struct {
		target        *object
		schema, query string
		key           any
	}{
		{&execution.node, "OrchestrationV2ExecutionNodeJson", "SELECT payload_json FROM orchestration_v2_projection_nodes WHERE thread_id=? AND node_id=?", run["rootNodeId"]},
		{&execution.attempt, "OrchestrationV2RunAttemptJson", "SELECT payload_json FROM orchestration_v2_projection_run_attempts WHERE thread_id=? AND attempt_id=?", run["activeAttemptId"]},
		{&provider, "OrchestrationV2ProviderThreadJson", "SELECT payload_json FROM orchestration_v2_projection_provider_threads WHERE thread_id=? AND provider_thread_id=?", run["providerThreadId"]},
	} {
		rows, err := storedObjects(tx, part.schema, part.query, id, part.key)
		if err != nil {
			return nil, nil, err
		}
		if len(rows) > 0 {
			*part.target = rows[0]
		}
	}
	return execution, provider, nil
}

// A committed resume still succeeds if the old queue entry cannot start.
// Republish its retained prompt and finish the incomplete run in a separate event batch.
func (s *Server) failIncompleteQueue(tx *sql.Tx, id string, run object, execution *preparedRun, provider object, ts string) error {
	items, err := storedObjects(tx, "OrchestrationV2TurnItemJson", "SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND run_id=? AND type='user_message' ORDER BY ordinal", id, run["id"])
	if err != nil {
		return err
	}
	node := execution.node
	meta := changeMeta(run["id"], node["id"], run["providerInstanceId"], nil)
	save := func(kind string, p object) error {
		p["status"], p["completedAt"] = "failed", ts
		return storeSystemThreadChange(tx, id, threadChange{kind, ts, p, meta, nil})
	}
	for _, item := range items {
		item["updatedAt"] = ts
		if err = save("turn-item.updated", item); err != nil {
			return err
		}
	}
	if node != nil {
		if execution.attempt != nil {
			if err = save("run-attempt.updated", execution.attempt); err != nil {
				return err
			}
		}
		if err = save("node.updated", node); err != nil {
			return err
		}
		if provider != nil {
			item := object{
				"id":   "turn-item:provider:" + launchIDPart(rawString(provider, "driver")) + ":native-item:" + launchIDPart("queued-start-failure:"+rawString(run, "id")),
				"type": "error", "threadId": id, "runId": run["id"], "nodeId": node["id"], "providerThreadId": provider["id"], "providerTurnId": nil, "nativeItemRef": nil, "parentItemId": nil,
				"title": "Queued provider could not start", "startedAt": ts, "updatedAt": ts,
				"failure": object{"class": "unknown", "message": "Provider turn failed.", "code": "queued_start_failed", "retryable": nil},
			}
			if err = save("turn-item.updated", item); err != nil {
				return err
			}
		}
	}
	run["queuePosition"] = nil
	if err = save("run.updated", run); err != nil {
		return err
	}
	if err = tx.Commit(); err == nil {
		s.notify("thread/" + id)
		s.notify("shell")
	}
	return err
}
