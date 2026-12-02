package server

import (
	"context"
	"errors"
	"time"
)

func nextTaskAfterRun(task object, startedAt string, completed time.Time) *string {
	if task["enabled"] != true {
		return nil
	}
	schedule := asObject(task["schedule"])
	if schedule["type"] == "once" {
		if ms, ok := legacyTime(startedAt); ok {
			completed = time.UnixMilli(ms)
		}
	}
	return nextScheduledTaskTime(schedule, completed)
}

func (s *Server) recoverScheduledTasks(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ids, err := queryIDs(ctx, tx, "SELECT rowid FROM scheduled_tasks WHERE last_run_status='running'")
	if err != nil {
		return err
	}
	at := time.Now()
	for _, row := range ids {
		task, err := s.scanScheduledTask(tx.QueryRowContext(ctx, scheduledTaskSelect+" WHERE rowid=?", row), "")
		var invalid *scheduledTaskDecodeError
		if err != nil && !errors.As(err, &invalid) {
			return err
		}
		var next *string
		if err == nil {
			next = nextTaskAfterRun(task, rawString(task, "lastRunAt"), at)
		}
		_, err = tx.ExecContext(ctx, `UPDATE scheduled_tasks SET last_run_status='failed',
			last_run_error='Run was interrupted by a server restart.',updated_at=?,
			next_run_at=CASE WHEN ? THEN next_run_at ELSE ? END,
			run_count=run_count+CASE WHEN EXISTS(SELECT 1 FROM scheduled_task_webhook_pending AS p
				WHERE p.task_id IS scheduled_tasks.task_id AND p.state='running'
				AND p.delivery_id=scheduled_tasks.last_run_webhook_delivery_id) THEN 0 ELSE 1 END
			WHERE rowid=? AND last_run_status='running'`, iso(at), invalid != nil, next, row)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}
