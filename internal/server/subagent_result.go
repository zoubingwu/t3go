package server

import (
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
)

const resultCandidates = ` FROM orchestration_v2_projection_subagents a JOIN orchestration_v2_projection_threads c ON c.thread_id=a.child_thread_id
 WHERE a.origin='app_owned'
 AND CASE WHEN json_valid(c.payload_json) THEN json_extract(c.payload_json,'$.lineage.relationshipToParent')='subagent'
 AND json_extract(c.payload_json,'$.lineage.parentThreadId') IS NOT NULL AND json_extract(c.payload_json,'$.forkedFrom.type')='node' ELSE 0 END
 AND json_extract(c.payload_json,'$.lineage.parentThreadId')=a.thread_id
 AND (json_extract(a.payload_json,'$.result') IS NULL OR (a.subagent_id=json_extract(c.payload_json,'$.forkedFrom.nodeId')
 AND (SELECT status FROM orchestration_v2_projection_runs WHERE thread_id=c.thread_id AND NOT(status='queued' AND json_extract(payload_json,'$.queueHeld') IS 1) ORDER BY ordinal DESC LIMIT 1) IN ('completed','interrupted','failed','cancelled','rolled_back')
 AND NOT EXISTS(SELECT 1 FROM orchestration_v2_projection_context_transfers WHERE source_thread_id=c.thread_id AND target_thread_id=a.thread_id AND type='subagent_result')))`

// Startup recovers stored work. Later events only advance tasks in the affected child threads.
func (s *Server) publishTaskResults(after int64) (int64, error) {
	var head int64
	if err := s.exportReaders.QueryRowContext(s.ctx, "SELECT coalesce(max(sequence),0) FROM orchestration_events").Scan(&head); err != nil {
		return after, err
	}
	if head == after {
		return head, nil
	}
	query := `SELECT json_object('id',a.subagent_id,'parent',a.thread_id)` + resultCandidates + `
 AND EXISTS(SELECT 1 FROM orchestration_v2_projection_runs r WHERE r.thread_id=c.thread_id
 AND (json_extract(c.payload_json,'$.forkedFrom.nodeId')=a.subagent_id OR json_extract(r.payload_json,'$.delegatedTaskId')=a.subagent_id))`
	var args []any
	if after >= 0 && after < head {
		query += ` AND c.thread_id IN (SELECT stream_id FROM orchestration_events WHERE sequence>? AND sequence<=? AND aggregate_kind='thread' AND application_event_version=2 AND event_type IN ('run.updated','subagent.updated','provider-thread.updated'))`
		args = []any{after, head}
	}
	candidates, err := objects(s.exportReaders, query+" ORDER BY json_extract(a.payload_json,'$.result') IS NOT NULL,a.started_at,a.subagent_id", args...)
	if err != nil {
		return after, err
	}
	var failed error
	for _, candidate := range candidates {
		if s.ctx.Err() != nil {
			return after, s.ctx.Err()
		}
		failed = errors.Join(failed, s.publishTaskResult(rawString(candidate, "parent"), rawString(candidate, "id")))
	}
	if failed != nil {
		return after, failed
	}
	return head, nil
}

func (s *Server) publishTaskResult(parent, id string) error {
	lock := s.lockQueue(parent)
	defer lock.Unlock()
	tx, err := s.db.BeginTx(s.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	tasks, err := objects(tx, `SELECT a.payload_json`+resultCandidates+` AND a.thread_id=? AND a.subagent_id=?`, parent, id)
	if err != nil || len(tasks) == 0 {
		return err
	}
	task := tasks[0]
	child := rawString(task, "childThreadId")
	var original, tagged bool
	err = tx.QueryRow(`SELECT json_extract(payload_json,'$.forkedFrom.nodeId')=?2, EXISTS(
 SELECT 1 FROM orchestration_v2_projection_runs WHERE thread_id=?1 AND json_extract(payload_json,'$.delegatedTaskId')=?2)
 FROM orchestration_v2_projection_threads WHERE thread_id=?1`, child, id).Scan(&original, &tagged)
	if err != nil {
		return err
	}
	var tag any
	if tagged {
		tag = id
	} else if !original {
		return nil
	}
	run, err := readyTaskRun(tx, task, tag)
	if err != nil {
		return err
	}
	thread, err := threadRow(tx, parent)
	if err != nil {
		return err
	}
	d := threadSettlement{tx: tx, thread: thread}
	ts := now()
	if run == nil {
		if !tagged {
			return nil
		}
		if err := d.syncActiveTask(task, ts); err != nil {
			return err
		}
	} else {
		var sent bool
		err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_context_transfers
 WHERE source_thread_id=? AND target_thread_id=? AND type='subagent_result' AND
 (json_extract(payload_json,'$.sourcePoint.runId')=? OR (? AND json_extract(payload_json,'$.sourcePoint.runId') IS NULL)))`, child, parent, run["id"], original).Scan(&sent)
		if err != nil || sent {
			return err
		}
		if err := d.finishChildTask(task, run, ts); err != nil {
			return err
		}
	}
	if len(d.changes) == 0 {
		return nil
	}
	for _, change := range d.changes {
		if err := storeSystemThreadChange(tx, parent, change); err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.signalStream("thread/"+parent, false)
	s.signalStream("shell", false)
	if run != nil {
		s.signalStream("thread/"+child, false)
		s.requestTaskWakes()
	}
	return nil
}

func (d *threadSettlement) syncActiveTask(task object, ts string) error {
	var status string
	err := d.tx.QueryRow(`SELECT CASE status WHEN 'queued' THEN CASE WHEN json_extract(payload_json,'$.queueHeld') THEN 'idle' ELSE 'pending' END
 WHEN 'waiting' THEN 'waiting' ELSE 'running' END FROM orchestration_v2_projection_runs
 WHERE thread_id=? AND json_extract(payload_json,'$.delegatedTaskId')=? AND status IN ('queued','starting','preparing','running','waiting')
 ORDER BY status<>'queued' DESC,ordinal DESC LIMIT 1`, task["childThreadId"], task["id"]).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil || task["status"] == status {
		return err
	}
	task["status"], task["updatedAt"], task["completedAt"] = status, ts, nil
	meta := changeMeta(task["runId"], task["id"], task["providerInstanceId"], nil)
	d.add("subagent.updated", ts, task, meta)
	return d.updateTaskCard(task, meta, false, ts)
}

func (d *threadSettlement) updateTaskCard(task, meta object, terminal bool, ts string) error {
	node, err := d.node(task["id"])
	if err != nil {
		return err
	}
	if node != nil {
		node["status"], node["completedAt"] = task["status"], task["completedAt"]
		if terminal {
			node["providerThreadId"] = task["providerThreadId"]
		}
		d.add("node.updated", ts, node, meta)
	}
	items, err := d.read("OrchestrationV2TurnItemJson", taskCardsSQL+` AND node_id=? AND json_extract(payload_json,'$.subagentId')=? ORDER BY ordinal LIMIT 1`, task["id"], task["id"])
	if err != nil || len(items) == 0 {
		return err
	}
	item := items[0]
	item["status"], item["updatedAt"], item["completedAt"] = task["status"], ts, task["completedAt"]
	if terminal {
		item["result"] = task["result"]
	}
	d.add("turn-item.updated", ts, item, meta)
	return nil
}

func (d *threadSettlement) finishChildTask(task, run object, ts string) error {
	outcome := rawString(run, "status")
	if outcome == "completed" || outcome == "cancelled" {
		for _, v := range arrayField(run, "restartCancelledBackgroundWork") {
			w := asObject(v)
			if w["awaited"] == true || w["kind"] != "shell" && w["kind"] != "monitor" {
				outcome = "interrupted"
				break
			}
		}
	}
	cancelled := task["cancelledRunId"] == run["id"]
	if outcome == "completed" && (cancelled || asObject(task["completionDelivery"])["state"] == "disposed") {
		var stopped bool
		err := d.tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND run_id=? AND type='run_interrupt_request' AND json_extract(payload_json,'$.providerTurnId') IS NOT NULL)`, run["threadId"], run["id"]).Scan(&stopped)
		if err != nil {
			return err
		}
		if cancelled || stopped {
			outcome = "interrupted"
		}
	}
	report, err := taskReport(d.tx, run, outcome)
	if err != nil {
		return err
	}
	task["status"], task["result"], task["providerThreadId"] = outcome, report.text, run["providerThreadId"]
	if outcome == "rolled_back" {
		task["status"] = "cancelled"
	}
	if cancelled {
		task["completionDelivery"] = object{"state": "disposed", "observedByRunId": nil}
	}
	task["completedAt"], task["updatedAt"] = ts, ts
	if err := d.planTaskDelivery(task, nil, false, true, ts); err != nil {
		return err
	}
	meta := changeMeta(task["runId"], task["id"], nil, task["driver"])
	if len(d.changes) == 0 {
		d.add("subagent.updated", ts, task, meta)
	}
	if err := d.updateTaskCard(task, meta, true, ts); err != nil {
		return err
	}
	return d.addResultTransfer(task, run, report, ts)
}

func (d *threadSettlement) addResultTransfer(task, run object, report childReport, ts string) error {
	child, parent := rawString(run, "threadId"), rawString(d.thread, "id")
	owner, err := d.deliveryRecord(deliveryRunSQL, task["runId"])
	if err != nil {
		return err
	}
	targetProvider := d.thread["providerInstanceId"]
	if owner != nil {
		targetProvider = owner["providerInstanceId"]
	}
	id := fmt.Sprintf("context-transfer:type:subagent_result:source-thread:%s:target-thread:%s:%s", launchIDPart(child), launchIDPart(parent), uuid.NewString())
	point, err := transferSourcePoint(d.tx, run, report.item)
	if err != nil {
		return err
	}
	transfer := object{"id": id, "type": "subagent_result", "sourceThreadId": child, "targetThreadId": parent, "sourcePoint": point, "basePoint": nil,
		"sourceProviderInstanceId": run["providerInstanceId"], "targetProviderInstanceId": targetProvider, "targetRunId": owner["id"], "status": "consumed",
		"resolution": nil, "createdBy": "system", "error": nil, "createdAt": ts, "updatedAt": ts, "consumedAt": ts}
	d.add("context-transfer.created", ts, transfer, changeMeta(owner["id"], nil, run["providerInstanceId"], nil))
	return nil
}

func transferSourcePoint(tx *sql.Tx, run object, item any) (object, error) {
	points, err := objects(tx, `SELECT json_object('threadId',?1,'runId',?2,'checkpointId',?3,'turnItemId',?4,
 'providerThreadRef',json((SELECT json_extract(payload_json,'$.nativeThreadRef') FROM orchestration_v2_projection_provider_threads WHERE thread_id=?1 AND provider_thread_id=?5)),
 'providerTurnRef',json((SELECT json_extract(payload_json,'$.nativeTurnRef') FROM orchestration_v2_projection_provider_turns WHERE thread_id=?1 AND
 (run_attempt_id=?6 OR provider_turn_id=(SELECT provider_turn_id FROM orchestration_v2_projection_run_attempts WHERE attempt_id=?6))
 ORDER BY run_attempt_id=?6 DESC,ordinal DESC LIMIT 1)))`, run["threadId"], run["id"], run["checkpointId"], item, run["providerThreadId"], run["activeAttemptId"])
	if err != nil {
		return nil, err
	}
	point := points[0]
	for k, v := range point {
		if v == nil {
			delete(point, k)
		}
	}
	return point, nil
}
