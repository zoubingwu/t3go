package server

import (
	"context"
	"fmt"
	"os"
	"time"
)

func (s *Server) pollScheduledTasks() {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for s.ctx.Err() == nil {
		if err := s.pollHookWindows(s.ctx, time.Now()); err != nil && s.ctx.Err() == nil {
			fmt.Fprintln(os.Stderr, "check pending webhook deliveries:", err)
		}
		if err := s.runDueSchedules(s.ctx, time.Now()); err != nil && s.ctx.Err() == nil {
			fmt.Fprintln(os.Stderr, "check due scheduled tasks:", err)
		}
		select {
		case <-s.ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (s *Server) runDueSchedules(ctx context.Context, at time.Time) error {
	ids, err := queryIDs(ctx, s.exportReaders, `SELECT task_id FROM scheduled_tasks WHERE enabled=1 AND next_run_at IS NOT NULL
		AND next_run_at<=? AND last_run_status<>'running' ORDER BY next_run_at,task_id`, iso(at))
	if err != nil {
		return err
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, err := s.runScheduledTask(ctx, id, "scheduled"); err != nil {
			fmt.Fprintln(os.Stderr, "run scheduled task:", err)
		}
	}
	return nil
}

func (s *Server) skipDueOccurrence(ctx context.Context, task object, at time.Time) (bool, error) {
	due, ok := legacyTime(rawString(task, "nextRunAt"))
	if task["enabled"] != true || !ok || due > at.UnixMilli() || task["lastRunStatus"] == "running" {
		return true, nil
	}
	kind := asObject(task["schedule"])["type"]
	var reason *string
	if kind == "fixed_time" && at.UnixMilli()-due > (10*time.Minute).Milliseconds() {
		msg := "Missed a scheduled run because the server was not running at that time."
		reason = &msg
	} else {
		if kind == "once" || task["threadId"] == nil {
			return false, nil
		}
		var held bool
		err := s.exportReaders.QueryRowContext(ctx, `SELECT MAX(COALESCE(json_extract(r.payload_json,'$.queueHeld'),0))
			FROM orchestration_v2_projection_runs r JOIN orchestration_v2_projection_messages m
			ON m.thread_id=r.thread_id AND m.message_id=json_extract(r.payload_json,'$.userMessageId')
			WHERE r.thread_id=? AND r.status='queued' AND json_extract(m.payload_json,'$.scheduledTaskId')=?
			HAVING COUNT(*)>0`, task["threadId"], task["id"]).Scan(&held)
		if err != nil {
			return false, nil
		}
		if held {
			msg := heldScheduleError
			reason = &msg
		}
	}
	return s.skipScheduledTask(ctx, task, at, reason)
}
func (s *Server) skipScheduledTask(ctx context.Context, task object, at time.Time, reason *string) (bool, error) {
	next := nextScheduledTaskTime(asObject(task["schedule"]), at)
	result, err := s.db.ExecContext(ctx, `UPDATE scheduled_tasks SET next_run_at=?,updated_at=?,
		last_run_status=CASE WHEN ? IS NOT NULL AND last_run_status IS ? AND last_run_error IS ? THEN 'failed' ELSE last_run_status END,
		last_run_error=CASE WHEN ? IS NOT NULL AND last_run_status IS ? AND last_run_error IS ? THEN ? ELSE last_run_error END
		WHERE task_id=? AND next_run_at IS ? AND last_run_at IS ?`,
		next, iso(at), reason, task["lastRunStatus"], task["lastRunError"], reason, task["lastRunStatus"], task["lastRunError"], reason, task["id"], task["nextRunAt"], task["lastRunAt"])
	if err != nil {
		return true, scheduledTaskError(rawString(task, "id"), "Could not reschedule missed schedule task run.", sqliteFailure(err))
	}
	if n, _ := result.RowsAffected(); n > 0 {
		s.notify("scheduledTasks")
	}
	return true, nil
}
