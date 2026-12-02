package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	"t3go/internal/workflows"
)

func (s *Server) workflowOperation(ctx context.Context, id, tag string, op workflows.Operation) (any, error) {
	if strings.HasPrefix(op.Method, "pulls.") || strings.HasPrefix(op.Method, "issues.") {
		return s.workflowForgeOperation(ctx, id, op)
	}
	if strings.HasPrefix(op.Method, "signal.") {
		return s.workflowStepSignal(ctx, op)
	}
	if strings.HasPrefix(op.Method, "runs.") {
		return s.workflowRunOperation(ctx, id, op)
	}
	if op.Method == "clock" {
		return nil, s.workflowClock(ctx, id, tag, op)
	}
	if op.Method == "await" {
		return s.awaitWorkflowWake(ctx, id, tag, op.Name)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var status string
	// Cancellation stops admitting new work. A step already in flight may still finish.
	finishing := op.Method == "fail" || (op.Method == "save" && strings.HasPrefix(op.Name, "step/"))
	if err = tx.QueryRowContext(ctx, "SELECT status FROM workflow_runs WHERE run_id=? AND (ended_at IS NULL OR (status='cancelled' AND ?))", id, finishing).Scan(&status); err != nil {
		return nil, err
	}
	if op.Method == "run" {
		return object{"status": status}, nil
	}
	if op.Method == "load" {
		return activityMessage(id, tag, op.Name, op.Attempt).saved(ctx, tx)
	}
	var value any
	at := now()
	switch op.Method {
	case "pool.ask":
		var place struct {
			Pool string
			Size float64
		}
		if err = json.Unmarshal(op.Value, &place); err == nil {
			_, err = tx.ExecContext(ctx, `INSERT INTO workflow_pool_places(pool,size,run_id,name,state) VALUES(?,?,?,?,'queued')
   ON CONFLICT(run_id,name) DO NOTHING`, place.Pool, place.Size, id, op.Name)
		}
	case "pool.leave":
		_, err = tx.ExecContext(ctx, "DELETE FROM workflow_pool_places WHERE run_id=? AND name=?", id, op.Name)
	case "start":
		var kind string
		if err = json.Unmarshal(op.Value, &kind); err != nil {
			return nil, err
		}
		var attempts int
		err = tx.QueryRowContext(ctx, `INSERT INTO workflow_steps(run_id,name,kind,status,attempts,started_at)
			VALUES(?,?,?,'running',1,?) ON CONFLICT(run_id,name) DO UPDATE SET
			status='running',attempts=attempts+1,detail=NULL,ended_at=NULL,started_at=excluded.started_at RETURNING attempts`, id, op.Name, kind, at).Scan(&attempts)
		value = attempts
	case "save":
		err = saveWorkflowActivity(ctx, tx, id, tag, op, at)
	case "fail":
		var detail string
		if err = json.Unmarshal(op.Value, &detail); err == nil {
			_, err = tx.ExecContext(ctx, "UPDATE workflow_steps SET status='failed',detail=?,ended_at=? WHERE run_id=? AND name=?", utf16Prefix(detail, 2000), at, id, op.Name)
		}
	case "pause":
		var failure struct {
			Reason string
			Held   *bool
		}
		if err = json.Unmarshal(op.Value, &failure); err == nil {
			_, err = tx.ExecContext(ctx, `UPDATE workflow_runs SET status='paused',pauses=pauses+1,detail=?,held=coalesce(?,held),updated_at=? WHERE run_id=? AND status!='paused'`, utf16Prefix(failure.Reason, 2000), failure.Held, at, id)
			if err == nil {
				err = journalWorkflowOutcome(ctx, tx, id, "paused", &failure.Reason, nil)
			}
		}
	case "subject":
		var subject object
		if err = json.Unmarshal(op.Value, &subject); err == nil {
			err = workflowSubject(ctx, tx, id, subject)
		}
	case "title":
		var title string
		if err = json.Unmarshal(op.Value, &title); err == nil {
			_, err = tx.ExecContext(ctx, "UPDATE workflow_runs SET title=? WHERE run_id=?", utf16Prefix(title, 200), id)
		}
	case "tags":
		_, err = tx.ExecContext(ctx, "UPDATE workflow_runs SET tags_json=? WHERE run_id=?", string(op.Value), id)
	default:
		value, err = workflowWaitOperation(ctx, tx, id, op, at)
	}
	if err != nil {
		return nil, err
	}
	if op.Method == "pool.ask" || op.Method == "pool.leave" || op.Method == "pause" {
		return nil, s.commitWorkflowPlaces(ctx, tx)
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	if op.Method == "wait.deliver" && value == "delivered" {
		s.workflows.wakeRun(id)
	} else {
		s.workflows.runUpdated()
	}
	return value, nil
}

func saveWorkflowActivity(ctx context.Context, tx *sql.Tx, id, tag string, op workflows.Operation, at string) error {
	full := string(op.Value)
	if full == "" {
		full = "null"
	}
	m := activityMessage(id, tag, op.Name, op.Attempt)
	req, err := m.request(ctx, tx, jsonValue(object{"name": op.Name, "attempt": op.Attempt, "withTransaction": false}))
	if err != nil {
		return err
	}
	if err = finishWorkflowMessage(ctx, tx, req, workflowComplete(json.RawMessage(full))); err != nil {
		return err
	}
	// The client projection can truncate a step result. Its journal always has the full value.
	name, step := strings.CutPrefix(op.Name, "step/")
	if !step {
		return nil
	}
	preview := workflowResultPreview(full)
	if _, err = tx.ExecContext(ctx, `UPDATE workflow_steps SET status='completed',detail=NULL,ended_at=?,result_json=?
	WHERE run_id=? AND name=?`, at, preview, id, name); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE workflow_runs SET pauses=0 WHERE run_id=? AND status!='paused' AND ended_at IS NULL", id)
	return err
}
