package server

import "database/sql"

type threadChange struct {
	kind, at              string
	payload, meta, thread object
}

func (c sidebarCommand) planChanges(tx *sql.Tx, t, input object, ts string) ([]threadChange, string, error) {
	if c.op == "thread.tool-overrides.set" {
		return c.changeToolOverrides(tx, t, input, ts)
	}
	if c.op == moveWorkspaceCommand {
		return c.planWorkspaceMove(tx, t, input, ts)
	}
	if c.op == "thread.metadata.update" {
		return c.planMetadata(tx, t, input, ts)
	}
	if c.op == "notification.delivery.accept" {
		d := threadSettlement{tx: tx, thread: t}
		err := d.settleTaskDelivery(input["messageId"], ts, false)
		return d.changes, "", err
	}
	if c.retry != nil {
		return c.retry.plan(tx, t, rawString(input, "runId"), ts)
	}
	if c.steer != nil {
		return c.promoteQueue(tx, t, input, ts)
	}
	if c.rollback != nil {
		return c.requestRollback(tx, t, input, ts)
	}
	if c.op == "checkpoint.rollback.fail" {
		if t["rollbackRequestId"] != input["requestId"] {
			return nil, "Rollback " + rawString(input, "requestId") + " is no longer the thread's current rollback.", nil
		}
		t["rollbackFailure"], t["updatedAt"] = object{"requestId": input["requestId"], "message": input["message"]}, ts
		return []threadChange{{"thread.metadata-updated", ts, t, changeMeta(nil, nil, t["providerInstanceId"], nil), t}}, "", nil
	}
	if c.provider != nil && c.op != "thread.metadata.update" {
		return c.configureThread(tx, t, input, ts)
	}
	if c.op == "subagent.stop" {
		return c.stopSubagent(tx, input, ts)
	}
	if c.op == "run.interrupt" || c.op == "thread.stop" {
		return c.stopQueue(tx, t, input, ts)
	}
	if c.op == "queue.resume" || c.op == "queued-run.start" {
		return c.resumeQueue(tx, t, input, ts)
	}
	if c.op == "queued-run.cancel" {
		return c.cancelQueue(tx, t, input)
	}
	if c.op == "queued-run.edit" {
		return c.editQueue(tx, t, input, ts)
	}
	if c.op == "queued-run.reorder" {
		return c.reorderQueue(tx, input, ts)
	}
	if c.op == "thread.settle" && t["archivedAt"] == nil {
		return c.settle(tx, t, input)
	}
	kind, payload, detail, err := c.apply(tx, t, input, ts)
	if kind == "" || err != nil {
		return nil, detail, err
	}
	return []threadChange{{kind, ts, payload, object{"providerInstanceId": t["providerInstanceId"]}, t}}, "", nil
}

func (v threadChange) eventThread(c sidebarCommand) string {
	if c.control != nil && c.control.native != nil {
		if owner := c.control.native.written[nativeEventKey{v.kind, rawString(v.payload, "id")}]; owner != "" {
			return owner
		}
	}
	if c.op == "message.dispatch" || c.continuation != nil {
		if owner := rawString(v.payload, "threadId"); owner != "" {
			return owner
		}
	}
	if c.op == "thread.fork" && v.kind == "thread.tags-updated" {
		return rawString(v.payload, "id")
	}
	if v.kind == "plan.updated" {
		return rawString(v.payload, "threadId")
	}
	return c.thread
}

func (v threadChange) append(tx *sql.Tx, c sidebarCommand, receiptID string) (int64, error) {
	owner := v.eventThread(c)
	if v.kind == "turn-item.updated" {
		var ordinal int64
		if next := c.continuation; next != nil && next.start != nil && next.start["id"] == v.payload["runId"] {
			ordinal = int64(queueNumber(next.start, "ordinal"))
		}
		if err := positionItemInRun(tx, owner, v.payload, ordinal); err != nil {
			return 0, err
		}
	}
	return threadEventRow(tx, newEventID(), owner, receiptID, v.kind, v.at, v.payload, v.meta)
}

func (v threadChange) project(tx *sql.Tx, c sidebarCommand) error {
	p := v.payload
	c.thread = v.eventThread(c)
	if v.thread != nil {
		if err := saveThreadProjection(tx, v.thread); err != nil {
			return err
		}
		fork := asObject(v.thread["forkedFrom"])
		if v.kind == "thread.created" && fork["type"] == "run" {
			_, err := tx.Exec(`UPDATE orchestration_v2_projection_threads SET fork_run_ids_json=(
 SELECT json_group_array(run_id) FROM orchestration_v2_projection_runs WHERE thread_id=?1 AND ordinal<=(SELECT ordinal FROM orchestration_v2_projection_runs WHERE thread_id=?1 AND run_id=?2) AND status!='rolled_back')
 WHERE thread_id=?3 AND fork_run_ids_json IS NULL`, fork["threadId"], fork["runId"], c.thread)
			return err
		}
		return nil
	}
	raw, id := jsonValue(p), p["id"]
	var err error
	switch v.kind {
	case "plan.updated":
		_, err = tx.Exec("UPDATE orchestration_v2_projection_plans SET status=?,payload_json=? WHERE plan_id=? AND thread_id=?", p["status"], raw, id, c.thread)
	case "runtime-request.updated":
		_, err = tx.Exec(`INSERT INTO orchestration_v2_projection_runtime_requests(runtime_request_id,thread_id,node_id,provider_turn_id,kind,status,created_at,resolved_at,payload_json) VALUES(?,?,?,?,?,?,?,?,?)
 ON CONFLICT(runtime_request_id) DO UPDATE SET thread_id=excluded.thread_id,node_id=excluded.node_id,provider_turn_id=excluded.provider_turn_id,kind=excluded.kind,status=excluded.status,created_at=excluded.created_at,resolved_at=excluded.resolved_at,payload_json=excluded.payload_json`, id, c.thread, p["nodeId"], p["providerTurnId"], p["kind"], p["status"], p["createdAt"], p["resolvedAt"], raw)
	case "turn-item.updated":
		err = storeTurnItem(tx, p)
	case "run.created", "run.updated":
		err = storeRun(tx, p)
	case "node.updated":
		err = storeNode(tx, p)
	case "run-attempt.created", "run-attempt.updated":
		err = storeAttempt(tx, c.thread, p)
	case "message.updated":
		err = storeMessage(tx, p)
	case "checkpoint.captured":
		_, err = tx.Exec(`INSERT INTO orchestration_v2_projection_checkpoints(checkpoint_id,thread_id,scope_id,run_id,node_id,ordinal_within_scope,app_run_ordinal,status,captured_at,payload_json)
		VALUES(?,?,?,?,?,?,?,?,?,?) ON CONFLICT(checkpoint_id) DO UPDATE SET thread_id=excluded.thread_id,scope_id=excluded.scope_id,run_id=excluded.run_id,node_id=excluded.node_id,ordinal_within_scope=excluded.ordinal_within_scope,app_run_ordinal=excluded.app_run_ordinal,status=excluded.status,captured_at=excluded.captured_at,payload_json=excluded.payload_json`, id, c.thread, p["scopeId"], p["runId"], p["nodeId"], p["ordinalWithinScope"], p["appRunOrdinal"], p["status"], p["capturedAt"], raw)
	case "checkpoint-scope.created":
		err = storeCheckpointScope(tx, p)
	case "provider-thread.updated":
		err = storeProviderThread(tx, p)
	case "provider-turn.updated":
		err = storeProviderTurn(tx, c.thread, p)
	case "context-handoff.updated":
		_, err = tx.Exec(`INSERT INTO orchestration_v2_projection_context_handoffs(context_handoff_id,thread_id,target_run_id,to_provider_thread_id,strategy,status,updated_at,payload_json) VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(context_handoff_id) DO UPDATE SET status=excluded.status,updated_at=excluded.updated_at,payload_json=excluded.payload_json`, id, p["threadId"], p["targetRunId"], p["toProviderThreadId"], p["strategy"], p["status"], p["updatedAt"], raw)
	case "context-transfer.created", "context-transfer.updated":
		_, err = tx.Exec(`INSERT INTO orchestration_v2_projection_context_transfers(context_transfer_id,source_thread_id,target_thread_id,target_run_id,type,status,source_provider,target_provider,source_provider_instance_id,target_provider_instance_id,updated_at,payload_json)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(context_transfer_id) DO UPDATE SET target_run_id=excluded.target_run_id,target_provider=excluded.target_provider,target_provider_instance_id=excluded.target_provider_instance_id,status=excluded.status,updated_at=excluded.updated_at,payload_json=excluded.payload_json`, id, p["sourceThreadId"], p["targetThreadId"], p["targetRunId"], p["type"], p["status"], p["sourceProviderInstanceId"], p["targetProviderInstanceId"], p["sourceProviderInstanceId"], p["targetProviderInstanceId"], p["updatedAt"], raw)
	case "subagent.updated":
		_, err = tx.Exec(`INSERT INTO orchestration_v2_projection_subagents(subagent_id,thread_id,run_id,parent_node_id,provider,driver,provider_instance_id,provider_thread_id,child_thread_id,origin,status,started_at,completed_at,updated_at,completion_delivery_state,payload_json)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(subagent_id) DO UPDATE SET thread_id=excluded.thread_id,run_id=excluded.run_id,parent_node_id=excluded.parent_node_id,provider=excluded.provider,driver=excluded.driver,provider_instance_id=excluded.provider_instance_id,provider_thread_id=excluded.provider_thread_id,child_thread_id=excluded.child_thread_id,origin=excluded.origin,status=excluded.status,started_at=excluded.started_at,completed_at=excluded.completed_at,updated_at=excluded.updated_at,completion_delivery_state=excluded.completion_delivery_state,payload_json=excluded.payload_json`, id, p["threadId"], p["runId"], p["parentNodeId"], p["providerInstanceId"], p["driver"], p["providerInstanceId"], p["providerThreadId"], p["childThreadId"], p["origin"], p["status"], p["startedAt"], p["completedAt"], p["updatedAt"], asObject(p["completionDelivery"])["state"], raw)
	case "run.output-submitted":
		_, err = tx.Exec("UPDATE orchestration_v2_projection_runs SET payload_json=json_set(payload_json,'$.output',json(?)) WHERE run_id=? AND thread_id=?", jsonValue(p["output"]), p["runId"], c.thread)
	case "run.background-work-cancelled":
		_, err = tx.Exec("UPDATE orchestration_v2_projection_runs SET payload_json=json_set(payload_json,'$.restartCancelledBackgroundWork',json(?)) WHERE run_id=? AND thread_id=?", jsonValue(p["restartCancelledBackgroundWork"]), p["runId"], c.thread)
	case "provider-session.attached", "provider-session.updated":
		err = storeProviderSession(tx, c.thread, p, v.kind == "provider-session.attached")
	case "provider-session.detached":
		_, err = tx.Exec("DELETE FROM orchestration_v2_projection_provider_session_bindings WHERE thread_id=? AND provider_session_id=?", c.thread, p["providerSessionId"])
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec("UPDATE orchestration_v2_projection_threads SET updated_at=?,payload_json=json_set(payload_json,'$.updatedAt',?) WHERE thread_id=?", v.at, v.at, c.thread)
	return err
}

func changeMeta(run, node, provider, driver any) object {
	m := object{}
	if run != nil {
		m["runId"] = run
	}
	if node != nil {
		m["nodeId"] = node
	}
	if provider != nil {
		m["providerInstanceId"] = provider
	}
	if driver != nil {
		m["driver"] = driver
	}
	return m
}

// Updating a legacy item reserves its durable position in the owning run's range.
func positionUpdatedItem(tx *sql.Tx, thread string, p object) error {
	return positionItemInRun(tx, thread, p, 0)
}

// A command may allocate a run and its first display position in the same event batch.
func positionItemInRun(tx *sql.Tx, thread string, p object, ordinal int64) error {
	var run, existing sql.NullInt64
	err := tx.QueryRow(`SELECT (SELECT ordinal FROM orchestration_v2_projection_runs WHERE thread_id=? AND run_id=?),
	(SELECT ordinal FROM orchestration_v2_turn_item_positions WHERE thread_id=? AND turn_item_id=?)`, thread, p["runId"], thread, p["id"]).Scan(&run, &existing)
	if err != nil {
		return err
	}
	if !run.Valid && ordinal > 0 {
		run = sql.NullInt64{Int64: ordinal, Valid: true}
	}
	base := run.Int64 * 1_000_000
	if existing.Valid && (!run.Valid || p["status"] == "pending" || existing.Int64 >= base && existing.Int64 < base+1_000_000) {
		p["ordinal"] = existing.Int64
		return nil
	}
	var pos int64
	err = tx.QueryRow(`INSERT INTO orchestration_v2_turn_item_positions(thread_id,turn_item_id,ordinal)
	SELECT ?,?,COALESCE(MAX(ordinal),?)+1 FROM orchestration_v2_turn_item_positions WHERE thread_id=? AND ordinal BETWEEN ? AND ?
	ON CONFLICT(thread_id,turn_item_id) DO UPDATE SET ordinal=excluded.ordinal RETURNING ordinal`, thread, p["id"], base, thread, base, base+999_999).Scan(&pos)
	if err == nil {
		p["ordinal"] = pos
	}
	return err
}
