package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"t3go/internal/workflows"
)

func (s *Server) recoverCancelledCleanups(defs map[string]workflows.Definition) {
	rows, err := s.exportReaders.QueryContext(s.ctx, `SELECT r.run_id,r.engine_tag,coalesce(s.attempts,0),s.ended_at FROM workflow_runs r
		LEFT JOIN workflow_steps s ON s.run_id=r.run_id AND s.name='onEnd'
		WHERE r.status='cancelled' AND (s.status IS NULL OR (s.status!='completed' AND s.attempts<5))`)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var id, tag string
		var attempts int
		var ended sql.NullString
		if err := rows.Scan(&id, &tag, &attempts, &ended); err != nil {
			return
		}
		if cleanupDue(attempts, ended) {
			s.launchCancelledCleanup(id, defs[tag])
		}
	}
}

func cleanupDue(attempts int, ended sql.NullString) bool {
	delays := [...]time.Duration{5 * time.Minute, 20 * time.Minute, 80 * time.Minute, 5 * time.Hour}
	if attempts > len(delays) {
		return false
	}
	if attempts < 1 || !ended.Valid {
		return true
	}
	ms, ok := legacyTime(ended.String)
	return !ok || !time.Now().Before(time.UnixMilli(ms).Add(delays[attempts-1]))
}

func (s *Server) launchCancelledCleanup(id string, d workflows.Definition) <-chan struct{} {
	if !d.HasCleanup || d.Module == nil || !d.Module.Retain() {
		return nil
	}
	done := make(chan struct{})
	if entry, exists := s.workflows.cleanups.LoadOrStore(id, done); exists {
		d.Module.Release()
		return entry.(chan struct{})
	}
	s.jobs.Go(func() {
		defer d.Module.Release()
		defer close(done)
		defer s.workflows.cleanups.Delete(id)
		if job, ok := s.workflows.runs.Load(id); ok {
			select {
			case <-job.(*workflowJob).done:
			case <-s.ctx.Done():
				return
			}
		}
		if err := s.cleanupWorkflow(s.ctx, id, d); err != nil && s.ctx.Err() == nil {
			fmt.Fprintln(os.Stderr, "workflow cancellation cleanup:", err)
		}
	})
	return done
}

func (s *Server) cleanupWorkflow(ctx context.Context, id string, d workflows.Definition) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var input string
	var reason, ended sql.NullString
	var attempts int
	err = tx.QueryRowContext(ctx, `SELECT coalesce(r.input_json,'null'),r.detail,coalesce(s.attempts,0),s.ended_at
		FROM workflow_runs r LEFT JOIN workflow_steps s ON s.run_id=r.run_id AND s.name='onEnd'
		WHERE r.run_id=? AND r.status='cancelled' AND coalesce(s.status,'')!='completed'`, id).Scan(&input, &reason, &attempts, &ended)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !cleanupDue(attempts, ended) {
		return nil
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO workflow_steps(run_id,name,kind,status,attempts,started_at)
		VALUES(?,'onEnd','step','running',1,?) ON CONFLICT(run_id,name) DO UPDATE
		SET status='running',attempts=attempts+1,detail=NULL,ended_at=NULL,started_at=excluded.started_at`, id, now())
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.workflows.runUpdated()
	req := object{"op": "cleanup", "tag": d.Tag, "runId": id, "input": json.RawMessage(input)}
	if reason.Valid {
		req["reason"] = reason.String
	}
	var result json.RawMessage
	err = d.Module.Call(ctx, req, &result, s.workflowHandler(id, d.Tag), nil)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	status := "completed"
	var detail *string
	if err != nil {
		status = "failed"
		message := utf16Prefix(err.Error(), 2000)
		detail = &message
	}
	_, err = s.db.ExecContext(ctx, "UPDATE workflow_steps SET status=?,detail=?,ended_at=? WHERE run_id=? AND name='onEnd'", status, detail, now(), id)
	if err == nil {
		s.workflows.runUpdated()
	}
	return err
}
