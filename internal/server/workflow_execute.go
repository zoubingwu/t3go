package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"

	"t3go/internal/workflows"
)

type workflowExecution struct {
	id, tag, status string
	ended           bool
	input           []byte
}

func (s *Server) startWorkflow(ctx context.Context, args object, defs map[string]workflows.Definition) (object, error) {
	name, key := rawString(args, "workflow"), rawString(args, "idempotencyKey")
	var latest workflows.Definition
	for _, d := range defs {
		if d.Summary.Name == name && (latest.Module == nil || d.Summary.Version > latest.Summary.Version) {
			latest = d
		}
	}
	if latest.Module == nil {
		return nil, workflowError("No workflow named " + name + " is registered.")
	}
	const byKey = "SELECT run_id,engine_tag,status,ended_at IS NOT NULL,input_json FROM workflow_runs WHERE workflow=? AND idempotency_key=?"
	var run workflowExecution
	err := s.exportReaders.QueryRowContext(ctx, byKey, name, key).Scan(&run.id, &run.tag, &run.status, &run.ended, &run.input)
	if err == nil && (run.tag != latest.Tag || run.ended) {
		s.launchWorkflow(run, defs[run.tag])
		return s.workflowRun(ctx, run.id)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if !latest.Module.Retain() {
		return nil, workflowError("The workflow definition changed while starting.")
	}
	defer latest.Module.Release()
	var prepared struct {
		ID    string          `json:"id"`
		Input json.RawMessage `json:"input"`
	}
	err = latest.Module.Call(ctx, object{"op": "prepare", "tag": latest.Tag, "key": key, "input": args["input"]}, &prepared, nil, nil)
	if err != nil {
		return nil, workflowError("The payload does not fit workflow " + name + ": " + err.Error())
	}
	if err = s.ensureWorkflowJournal(ctx); err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	at := now()
	inserted, err := tx.ExecContext(ctx, `INSERT INTO workflow_runs(run_id,workflow,version,engine_tag,idempotency_key,title,status,input_json,started_at,updated_at)
		VALUES(?,?,?,?,?,?,'running',?,?,?) ON CONFLICT DO NOTHING`, prepared.ID, name, latest.Summary.Version, latest.Tag, key, name+" "+key, string(prepared.Input), at, at)
	if err != nil {
		return nil, err
	}
	err = tx.QueryRowContext(ctx, byKey, name, key).Scan(&run.id, &run.tag, &run.status, &run.ended, &run.input)
	if err != nil {
		return nil, err
	}
	if !run.ended {
		if _, err = workflowRootMessage(ctx, tx, run.id); err != nil {
			return nil, err
		}
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	if n, _ := inserted.RowsAffected(); n != 0 {
		s.workflows.runUpdated()
	}
	s.launchWorkflow(run, defs[run.tag])
	return s.workflowRun(ctx, run.id)
}

func (s *Server) launchWorkflow(run workflowExecution, d workflows.Definition) {
	if run.ended || (run.status != "running" && run.status != "waiting") || run.input == nil || d.Module == nil || !d.Module.Retain() {
		return
	}
	ctx, cancel := context.WithCancel(s.ctx)
	interrupted := make(chan struct{})
	job := &workflowJob{wake: make(chan struct{}), cancel: cancel, done: make(chan struct{}), interrupt: sync.OnceFunc(func() { close(interrupted) })}
	if _, already := s.workflows.runs.LoadOrStore(run.id, job); already {
		cancel()
		d.Module.Release()
		return
	}
	s.jobs.Go(func() {
		defer d.Module.Release()
		defer close(job.done)
		defer s.workflows.runs.Delete(run.id)
		defer cancel()
		if err := s.executeWorkflow(ctx, run, d, interrupted); err != nil && ctx.Err() == nil {
			fmt.Fprintln(os.Stderr, "execute workflow:", err)
		}
	})
}

func (s *Server) executeWorkflow(ctx context.Context, run workflowExecution, d workflows.Definition, interrupt <-chan struct{}) error {
	// A duplicate start may finish preparing after the first execution already ended.
	var live bool
	if err := s.exportReaders.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM workflow_runs WHERE run_id=? AND status IN ('running','waiting') AND ended_at IS NULL)", run.id).Scan(&live); err != nil || !live {
		return err
	}
	if err := s.ensureWorkflowJournal(ctx); err != nil {
		return err
	}
	var result struct {
		Status string          `json:"status"`
		Reason *string         `json:"reason"`
		Value  json.RawMessage `json:"value"`
	}
	err := d.Module.Call(ctx, object{"op": "execute", "tag": d.Tag, "runId": run.id, "input": json.RawMessage(run.input)}, &result, s.workflowHandler(run.id, run.tag), interrupt)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	tx, txErr := s.db.BeginTx(ctx, nil)
	if txErr != nil {
		return txErr
	}
	defer tx.Rollback()
	at := now()
	var changed sql.Result
	if err != nil {
		detail := err.Error()
		result.Reason = &detail
		result.Status = "paused"
		changed, err = tx.ExecContext(ctx, "UPDATE workflow_runs SET status='paused',detail=?,pauses=pauses+1,updated_at=? WHERE run_id=? AND status!='paused' AND ended_at IS NULL", detail, at, run.id)
	} else {
		changed, err = tx.ExecContext(ctx, `UPDATE workflow_runs SET status=?,detail=?,result_json=?,pauses=0,updated_at=?,ended_at=?,
		input_json=CASE WHEN ?='skipped' AND parent_run_id IS NULL THEN NULL ELSE input_json END WHERE run_id=? AND ended_at IS NULL AND status!='paused'`, result.Status, result.Reason, string(result.Value), at, at, result.Status, run.id)
	}
	if err != nil {
		return err
	}
	if n, _ := changed.RowsAffected(); n == 0 {
		return nil
	}
	if err = journalWorkflowOutcome(ctx, tx, run.id, result.Status, result.Reason, result.Value); err != nil {
		return err
	}
	if err = tx.Commit(); err == nil {
		s.workflows.runUpdated()
	}
	return err
}
