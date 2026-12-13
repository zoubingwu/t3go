package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"time"
)

func (s *Server) runScheduledTask(ctx context.Context, id, trigger string) (object, error) {
	return s.runScheduled(ctx, id, trigger, nil)
}

func (s *Server) runScheduled(ctx context.Context, id, trigger string, job *hookJob) (object, error) {
	task, err := s.scheduledTask(ctx, id)
	if err != nil {
		return nil, err
	}
	if trigger == "manual" && asObject(task["schedule"])["type"] == "webhook" {
		return nil, scheduledTaskError(id, "Webhook tasks run when their URL receives a request.", nil)
	}
	if _, busy := s.activeSchedules.LoadOrStore(id, true); busy {
		if trigger == "scheduled" {
			return object{"task": task}, nil
		}
		return nil, scheduledTaskError(id, "Schedule task is already running.", nil)
	}
	defer s.activeSchedules.Delete(id)
	task, err = s.scheduledTask(ctx, id)
	if err != nil {
		return nil, err
	}
	start := time.Now()
	if trigger == "scheduled" {
		if skip, err := s.skipDueOccurrence(ctx, task, start); skip || err != nil {
			return object{"task": task}, err
		}
		if gate := rawString(task, "gateScript"); gate != "" {
			passed, reason := s.checkScheduleGate(ctx, task, gate)
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			fresh, err := s.scheduledTask(ctx, id)
			if err != nil || fresh["updatedAt"] != task["updatedAt"] {
				return object{"task": task}, err
			}
			start = time.Now()
			if !passed {
				_, err = s.skipScheduledTask(ctx, task, start, reason)
				return object{"task": task}, err
			}
		}
	}
	ts := iso(start)
	if job != nil {
		if reason := s.hookSkipped(task, job); reason != "" {
			return nil, errors.New(reason)
		}
	}
	if err := s.markScheduleStarted(ctx, id, ts, job); err != nil {
		return nil, err
	}
	s.notify("scheduledTasks")
	fire := fmt.Sprintf("%s:%d:%s", id, start.UnixMilli(), trigger)
	if job != nil {
		fire = id + ":webhook:" + job.id
		task = maps.Clone(task)
		task["prompt"] = job.prompt
	}
	message := "scheduled-task-message:" + fire
	thread, dispatchErr := s.dispatchSchedule(ctx, task, "scheduled-task:"+fire, message)
	if job != nil {
		job.started = dispatchErr == nil
	}
	recorded, written, err := s.finishScheduledRun(task, ts, dispatchErr, job)
	if err != nil {
		completed := time.Now()
		_, _ = s.db.Exec(`UPDATE scheduled_tasks SET last_run_status='failed',last_run_error=?,next_run_at=?,updated_at=?,run_count=run_count+CASE WHEN EXISTS(SELECT 1 FROM scheduled_task_webhook_pending WHERE delivery_id=scheduled_tasks.last_run_webhook_delivery_id AND state='running') THEN 0 ELSE 1 END
			WHERE task_id=? AND last_run_status='running' AND last_run_at=?`, err.Error(), nextTaskAfterRun(task, ts, completed), iso(completed), id, ts)
		s.notify("scheduledTasks")
		return nil, err
	}
	if written {
		s.notify("scheduledTasks")
		if thread != "" && dispatchErr == nil {
			s.watchScheduledRun(id, ts, thread, message)
		}
	}
	result := object{"task": recorded, "threadId": nil, "dispatchFailed": dispatchErr != nil}
	if dispatchErr == nil && thread != "" {
		result["threadId"] = thread
	}
	return result, nil
}

func (s *Server) dispatchSchedule(ctx context.Context, task object, command, message string) (string, error) {
	id := rawString(task, "id")
	thread := rawString(task, "threadId")
	cmd := object{"commandId": command, "messageId": message, "scheduledTaskId": id, "text": task["prompt"], "attachments": []any{}}
	if thread == "" {
		input := object{"commandId": command, "initialMessage": cmd}
		for _, k := range []string{"projectId", "title", "modelSelection", "runtimeMode", "interactionMode", "workspaceStrategy", "createdBy", "creationSource"} {
			input[k] = task[k]
		}
		launched, err := s.launch(input)
		if err != nil {
			var failure *threadLaunchFailure
			if errors.As(err, &failure) {
				err = fmt.Errorf("Thread launch %s failed during %s.", command, failure.operation)
			}
			return "", err
		}
		thread = rawString(launched, "threadId")
		if task["threadMode"] != "new_thread" {
			if err := s.bindFirstScheduledThread(ctx, task, thread); err != nil {
				fmt.Fprintln(os.Stderr, "Could not bind a scheduled task to its first thread.", err)
			}
		}
		return thread, nil
	}
	t, err := threadRow(s.exportReaders, thread)
	if errors.Is(err, sql.ErrNoRows) || err == nil && t["deletedAt"] != nil {
		return "", fmt.Errorf("Thread %s was not found in project %s.", thread, task["projectId"])
	}
	if err != nil {
		return "", err
	}
	if t["archivedAt"] != nil {
		return "", fmt.Errorf("Thread %s is archived and cannot receive messages.", thread)
	}
	if err := s.restoreSendWorkspace(ctx, t); err != nil {
		return "", fmt.Errorf("Couldn't recreate the missing workspace of thread %s, so the message was not sent. %s", thread, err)
	}
	cmd["threadId"], cmd["type"], cmd["createdBy"], cmd["creationSource"] = thread, "message.dispatch", task["createdBy"], task["creationSource"]
	cmd["dispatchMode"], cmd["explicitQueue"] = object{"type": "queue_after_active"}, true
	if task["threadMode"] == "fresh_session" {
		cmd["freshContext"] = true
	}
	_, err = s.beginTurn(cmd)
	return thread, err
}

func (s *Server) bindFirstScheduledThread(ctx context.Context, task object, thread string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE scheduled_tasks SET thread_id=? WHERE task_id=? AND created_at=? AND project_id=? AND thread_id IS NULL AND thread_mode!='new_thread'`, thread, task["id"], task["createdAt"], task["projectId"])
	if err != nil {
		return err
	}
	var deleted bool
	err = s.exportReaders.QueryRowContext(ctx, "SELECT deleted_at IS NOT NULL FROM orchestration_v2_projection_threads WHERE thread_id=?", thread).Scan(&deleted)
	if errors.Is(err, sql.ErrNoRows) || err == nil && deleted {
		return s.cleanDeletedThread(thread, "scheduled-tasks.cleanup")
	}
	return err
}

func (s *Server) finishScheduledRun(task object, started string, dispatchErr error, job *hookJob) (object, bool, error) {
	id := rawString(task, "id")
	completed := time.Now()
	relay := s.webhookRelayBase()
	tx, err := s.db.Begin()
	fail := func(err error) error {
		return scheduledTaskError(id, "Could not record schedule task run.", sqliteFailure(err))
	}
	if err != nil {
		return nil, false, fail(err)
	}
	defer tx.Rollback()
	current, err := s.scanScheduledTask(tx.QueryRow(scheduledTaskSelect+" WHERE task_id=?", id), relay)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, false, err
	}
	source := current
	if source == nil {
		source = task
	}
	next := nextTaskAfterRun(source, started, completed)
	status := "succeeded"
	var cause *string
	if dispatchErr != nil {
		status = "failed"
		msg := dispatchErr.Error()
		cause = &msg
	}
	recorded := maps.Clone(source)
	recorded["updatedAt"], recorded["lastRunAt"], recorded["nextRunAt"] = iso(completed), started, next
	recorded["lastRunStatus"], recorded["lastRunError"], recorded["runCount"] = status, cause, source["runCount"].(float64)+1
	if current == nil {
		return recorded, false, nil
	}
	if job != nil && job.persisted {
		state := "completed"
		if dispatchErr != nil {
			state = "failed"
		}
		res, err := tx.Exec("UPDATE scheduled_task_webhook_pending SET state=? WHERE delivery_id=? AND state NOT IN ('completed','failed')", state, job.id)
		if err != nil {
			return nil, false, fail(err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			var done bool
			if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM scheduled_task_webhook_pending WHERE delivery_id=?)", job.id).Scan(&done); err != nil {
				return nil, false, fail(err)
			}
			if done {
				return current, false, nil
			}
		}
	}
	result, err := tx.Exec(`UPDATE scheduled_tasks SET updated_at=?,next_run_at=?,last_run_status=?,last_run_error=?,run_count=run_count+1
		WHERE task_id=? AND last_run_at=? AND last_run_status='running'`, iso(completed), next, status, cause, id, started)
	if err != nil {
		return nil, false, fail(err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return nil, false, fail(err)
	}
	if err = tx.Commit(); err != nil {
		return nil, false, fail(err)
	}
	if n == 0 {
		return current, false, nil
	}
	return recorded, true, nil
}

const heldScheduleError = "A previous occurrence is held in the thread queue. Resume or remove it to run this task again."

func (s *Server) watchScheduledRun(id, started, thread, message string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return
	}
	sub := &streamSubscription{topic: "thread/" + thread, wake: make(chan struct{}, 1)}
	s.subs[sub] = struct{}{}
	s.jobs.Go(func() {
		defer func() { s.mu.Lock(); delete(s.subs, sub); s.mu.Unlock() }()
		ctx, cancel := context.WithTimeout(s.ctx, 24*time.Hour)
		defer cancel()
		var run string
		if s.exportReaders.QueryRowContext(ctx, `SELECT run_id FROM orchestration_v2_projection_runs WHERE thread_id=? AND json_extract(payload_json,'$.userMessageId')=? ORDER BY ordinal LIMIT 1`, thread, message).Scan(&run) != nil {
			return
		}
		for ctx.Err() == nil {
			var status string
			var root *string
			if s.exportReaders.QueryRowContext(ctx, `SELECT status,json_extract(payload_json,'$.rootNodeId') FROM orchestration_v2_projection_runs WHERE thread_id=? AND run_id=?`, thread, run).Scan(&status, &root) != nil {
				return
			}
			if waitRunEnded(status) {
				s.recordScheduledOutcome(ctx, id, started, thread, message, run, root, status)
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-sub.wake:
			}
		}
	})
}

func (s *Server) recordScheduledOutcome(ctx context.Context, id, started, thread, message, run string, root *string, status string) {
	var result sql.Result
	var err error
	switch status {
	case "completed":
		result, err = s.db.ExecContext(ctx, `DELETE FROM scheduled_tasks WHERE task_id=? AND last_run_at=? AND last_run_status='succeeded' AND next_run_at IS NULL
			AND json_extract(schedule_json,'$.type')='once' AND julianday(last_run_at)>=julianday(json_extract(schedule_json,'$.runAt'))`, id, started)
	default:
		why := map[string]string{"failed": "The run failed.", "interrupted": "The run was stopped.", "cancelled": "The run was cancelled.", "rolled_back": "The run was rolled back."}[status]
		if status == "cancelled" {
			var current string
			if s.exportReaders.QueryRowContext(ctx, "SELECT run_id FROM orchestration_v2_projection_messages WHERE thread_id=? AND message_id=?", thread, message).Scan(&current) != nil || current != run {
				return
			}
		}
		if status == "failed" {
			var detail string
			if s.exportReaders.QueryRowContext(ctx, `SELECT json_extract(payload_json,'$.failure.message') FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND run_id=? AND node_id IS ? AND type='error' AND status='failed' ORDER BY julianday(updated_at) DESC,ordinal DESC,turn_item_id DESC LIMIT 1`, thread, run, root).Scan(&detail) == nil {
				why = detail
			}
		}
		result, err = s.db.ExecContext(ctx, `UPDATE scheduled_tasks SET last_run_status='failed',last_run_error=? WHERE task_id=? AND last_run_at=?
			AND (last_run_status='succeeded' OR (last_run_status='failed' AND last_run_error=?))`, why, id, started, heldScheduleError)
	}
	if err == nil {
		if n, _ := result.RowsAffected(); n > 0 {
			s.notify("scheduledTasks")
		}
	}
}
