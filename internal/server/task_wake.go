package server

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/google/uuid"
)

func (s *Server) requestTaskWakes() {
	select {
	case s.taskWake <- struct{}{}:
	default:
	}
}

// A reservation and its message are durable. Replay outstanding reservations
// after a restart or a transient failure, using the reserved message ID.
func (s *Server) deliverTaskWakes() {
	var retry <-chan time.Time
	cursor := int64(-1)
	s.requestTaskWakes()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.taskWake:
		case <-retry:
		}
		retry = nil
		var err error
		cursor, err = s.publishTaskResults(cursor)
		if err := errors.Join(err, s.offerTaskWakes()); err != nil && s.ctx.Err() == nil {
			fmt.Fprintln(os.Stderr, "deliver delegated task results:", err)
			retry = time.After(5 * time.Second)
		}
	}
}

func (s *Server) offerTaskWakes() error {
	rows, err := objects(s.exportReaders, `SELECT DISTINCT json_object('threadId',r.thread_id,'projectId',t.project_id,'instance',t.provider_instance_id,'parentRunId',r.run_id,'generation',json_extract(r.payload_json,'$.delegatedCompletion.delivery.generation'),
 'messageId',json_extract(r.payload_json,'$.delegatedCompletion.delivery.messageId')) FROM orchestration_v2_projection_subagents a
 JOIN orchestration_v2_projection_runs r ON r.run_id=a.run_id AND r.thread_id=a.thread_id
 JOIN orchestration_v2_projection_threads t ON t.thread_id=r.thread_id
 JOIN orchestration_v2_projection_provider_threads p ON p.thread_id=t.thread_id AND p.provider_thread_id=json_extract(r.payload_json,'$.providerThreadId')
 LEFT JOIN orchestration_v2_projection_messages m ON m.message_id=json_extract(r.payload_json,'$.delegatedCompletion.delivery.messageId')
 WHERE a.origin='app_owned' AND a.completion_delivery_state='claimed' AND t.deleted_at IS NULL AND t.archived_at IS NULL
 AND json_extract(r.payload_json,'$.delegatedCompletion.disposition')='open' AND json_array_length(r.payload_json,'$.delegatedCompletion.delivery.taskIds')>0
 AND m.message_id IS NULL ORDER BY r.thread_id,r.ordinal`)
	if err != nil {
		return err
	}
	var failure error
	for _, r := range rows {
		if s.ctx.Err() != nil {
			return s.ctx.Err()
		}
		if !s.launchProviderEnabled(rawString(r, "projectId"), rawString(r, "instance")) {
			failure = errors.Join(failure, s.disposeDisabledTaskWake(r))
			continue
		}
		owner := object{"parentRunId": r["parentRunId"], "generation": r["generation"]}
		cmd := object{"type": "message.dispatch", "commandId": "command:fixture:delegated-completion:dispatch:" + uuid.NewString(), "threadId": r["threadId"], "messageId": r["messageId"], "attachments": []any{}, "createdBy": "agent", "creationSource": "server", "dispatchMode": object{"type": "queue_after_active"}, "delegatedCompletion": owner}
		if _, err := s.beginTurn(cmd); err != nil {
			var refusal *rpcFailure
			if errors.As(err, &refusal) && rawString(refusal.value, "detail") == staleTaskDelivery {
				continue
			}
			failure = errors.Join(failure, err)
		}
	}
	return failure
}

const staleTaskDelivery = "Delegated completion delivery is no longer dispatchable."

func prepareTaskMessage(tx *sql.Tx, cmd object) (string, error) {
	if cmd["createdBy"] != "agent" || cmd["creationSource"] != "server" || asObject(cmd["dispatchMode"])["type"] != "queue_after_active" {
		return "Delegated completion delivery must be a server-created queued message.", nil
	}
	owner := asObject(cmd["delegatedCompletion"])
	d := threadSettlement{tx: tx, thread: object{"id": cmd["threadId"]}}
	parent, err := d.deliveryRecord(deliveryRunSQL, owner["parentRunId"])
	if err != nil {
		return "", err
	}
	cohort := asObject(parent["delegatedCompletion"])
	delivery := asObject(cohort["delivery"])
	if cohort["disposition"] != "open" || delivery == nil || delivery["generation"] != owner["generation"] || delivery["messageId"] != cmd["messageId"] {
		return staleTaskDelivery, nil
	}
	var duplicate bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_messages m LEFT JOIN orchestration_v2_projection_runs r ON m.run_id=r.run_id
 WHERE m.thread_id=? AND m.message_id=? AND NOT coalesce((json_type(m.payload_json,'$.delegatedCompletion')='object' AND
 json_extract(r.payload_json,'$.userMessageId')!=m.message_id AND (r.status IN ('completed','failed','interrupted','cancelled','rolled_back') OR
 (SELECT status FROM orchestration_v2_projection_provider_turns t WHERE t.thread_id=r.thread_id AND t.run_attempt_id=json_extract(r.payload_json,'$.activeAttemptId') ORDER BY t.ordinal DESC LIMIT 1)='completed')),0))`, cmd["threadId"], cmd["messageId"]).Scan(&duplicate)
	if err != nil {
		return "", err
	}
	if duplicate && cmd["steerFollowUpOfRunId"] == nil {
		return staleTaskDelivery, nil
	}
	ids := arrayField(delivery, "taskIds")
	tasks, err := objects(tx, "SELECT payload_json FROM orchestration_v2_projection_subagents WHERE thread_id=? AND subagent_id IN (SELECT value FROM json_each(?))", cmd["threadId"], jsonValue(ids))
	if err != nil {
		return "", err
	}
	owner["taskIds"] = ids
	cmd["text"] = wakeDetail(ids, tasks)
	return "", nil
}

func stampTaskWork(tx *sql.Tx, thread string, run object) error {
	var started *string
	err := tx.QueryRow(`SELECT (SELECT coalesce(json_extract(payload_json,'$.workStartedAt'),json_extract(payload_json,'$.startedAt'),requested_at)
 FROM orchestration_v2_projection_runs WHERE thread_id=? AND json_extract(payload_json,'$.startedAt') IS NOT NULL
 ORDER BY julianday(json_extract(payload_json,'$.startedAt')) DESC,ordinal DESC LIMIT 1)`, thread).Scan(&started)
	if started != nil {
		run["workStartedAt"] = *started
	}
	return err
}

func (s *Server) disposeDisabledTaskWake(reservation object) error {
	tx, err := s.db.BeginTx(s.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	thread := rawString(reservation, "threadId")
	t, err := threadRow(tx, thread)
	if err != nil {
		return err
	}
	if s.launchProviderEnabled(rawString(t, "projectId"), rawString(t, "providerInstanceId")) {
		s.requestTaskWakes()
		return nil
	}
	d := threadSettlement{tx: tx, thread: t}
	parent, err := d.deliveryRecord(deliveryRunSQL, reservation["parentRunId"])
	if err != nil {
		return err
	}
	delivery := asObject(asObject(parent["delegatedCompletion"])["delivery"])
	if delivery["messageId"] != reservation["messageId"] || delivery["generation"] != reservation["generation"] {
		return nil
	}
	tasks, err := d.read("OrchestrationV2SubagentJson", `SELECT payload_json FROM orchestration_v2_projection_subagents WHERE thread_id=? AND origin='app_owned'
 AND subagent_id IN (SELECT value FROM json_each(?))`, jsonValue(delivery["taskIds"]))
	if err != nil {
		return err
	}
	seq, err := threadSequence(tx, thread)
	if err != nil {
		return err
	}
	for _, id := range arrayField(delivery, "taskIds") {
		task := recordWithField(tasks, "id", id)
		if task == nil {
			continue
		}
		ts := now()
		d.changes = nil
		if err := d.resolveTaskDelivery(task, nil, true, ts); err != nil {
			return err
		}
		c := sidebarCommand{thread: thread, id: "command:fixture:delegated-completion:dispose-disabled:" + uuid.NewString(), op: "delegated_task.completion-delivery.dispose"}
		if _, err := c.recordChanges(tx, d.changes, ts, seq); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.signalStream("shell", false)
	s.signalStream("thread/"+thread, false)
	return nil
}
