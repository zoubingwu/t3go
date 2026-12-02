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
	id, err := s.startWorkflowID(ctx, args, defs, workflowStartOptions{})
	if err != nil {
		return nil, err
	}
	return s.workflowRun(ctx, id)
}

type workflowStartOptions struct {
	Version    *float64
	Serialized string
	Parent     *struct {
		RunID string
		Wait  string
	}
	Subject          object
	triggerReference object
}

func (s *Server) startWorkflowID(ctx context.Context, args object, defs map[string]workflows.Definition, options workflowStartOptions) (string, error) {
	name, key := rawString(args, "workflow"), rawString(args, "idempotencyKey")
	var latest workflows.Definition
	for _, d := range defs {
		if d.Summary.Name == name && (options.Version == nil || *options.Version == d.Summary.Version) && (latest.Module == nil || d.Summary.Version > latest.Summary.Version) {
			latest = d
		}
	}
	if latest.Module == nil {
		if options.Version != nil {
			return "", workflowError("Version " + jsJSON(*options.Version) + " of workflow " + name + " is not registered.")
		}
		return "", workflowError("No workflow named " + name + " is registered.")
	}
	const byKey = "SELECT run_id,engine_tag,status,ended_at IS NOT NULL,input_json,parent_run_id,parent_wait FROM workflow_runs WHERE workflow=? AND idempotency_key=?"
	var run workflowExecution
	var parent, wait *string
	checkParent := func() error {
		if options.Parent != nil && (parent == nil || wait == nil || *parent != options.Parent.RunID || *wait != options.Parent.Wait) {
			return workflowError("Run " + run.id + " of " + name + " was started by something else under this key, so it cannot be invoked. Give the invoke a key of its own.")
		}
		return nil
	}
	err := s.exportReaders.QueryRowContext(ctx, byKey, name, key).Scan(&run.id, &run.tag, &run.status, &run.ended, &run.input, &parent, &wait)
	if err == nil && (run.tag != latest.Tag || run.ended) {
		if err = checkParent(); err != nil {
			return "", err
		}
		s.launchWorkflow(run, defs[run.tag])
		return run.id, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if !latest.Module.Retain() {
		return "", workflowError("The workflow definition changed while starting.")
	}
	defer latest.Module.Release()
	var prepared struct {
		ID    string          `json:"id"`
		Input json.RawMessage `json:"input"`
	}
	err = latest.Module.Call(ctx, object{"op": "prepare", "tag": latest.Tag, "key": key, "input": args["input"], "serialized": options.Serialized}, &prepared, nil, nil)
	if err != nil {
		return "", workflowError("The payload does not fit workflow " + name + ": " + err.Error())
	}
	if err = s.ensureWorkflowJournal(ctx); err != nil {
		return "", err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	at := now()
	if options.Parent != nil {
		parent = &options.Parent.RunID
		wait = &options.Parent.Wait
	}
	inserted, err := tx.ExecContext(ctx, `INSERT INTO workflow_runs(run_id,workflow,version,engine_tag,idempotency_key,title,status,input_json,started_at,updated_at,parent_run_id,parent_wait)
		VALUES(?,?,?,?,?,?,'running',?,?,?,?,?) ON CONFLICT DO NOTHING`, prepared.ID, name, latest.Summary.Version, latest.Tag, key, name+" "+key, string(prepared.Input), at, at, parent, wait)
	if err != nil {
		return "", err
	}
	err = tx.QueryRowContext(ctx, byKey, name, key).Scan(&run.id, &run.tag, &run.status, &run.ended, &run.input, &parent, &wait)
	if err != nil {
		return "", err
	}
	if err = checkParent(); err != nil {
		return "", err
	}
	if n, _ := inserted.RowsAffected(); n != 0 && options.Subject != nil {
		if err = workflowSubject(ctx, tx, run.id, options.Subject); err != nil {
			return "", err
		}
	}
	if n, _ := inserted.RowsAffected(); n != 0 && options.triggerReference != nil {
		if _, _, err = saveWorkflowReference(ctx, tx, run.id, nil, options.triggerReference); err != nil {
			return "", err
		}
	}
	if !run.ended {
		if _, err = workflowRootMessage(ctx, tx, run.id); err != nil {
			return "", err
		}
	}
	if err = tx.Commit(); err != nil {
		return "", err
	}
	if n, _ := inserted.RowsAffected(); n != 0 {
		s.workflows.runUpdated()
	}
	s.launchWorkflow(run, defs[run.tag])
	return run.id, nil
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
	live, err := s.awaitWorkflowPlaces(ctx, run.id, interrupt)
	if err != nil || !live {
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
	err = d.Module.Call(ctx, object{"op": "execute", "tag": d.Tag, "runId": run.id, "input": json.RawMessage(run.input)}, &result, s.workflowHandler(run.id, run.tag), interrupt)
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
	var parent string
	if result.Status != "paused" {
		parent, err = notifyWorkflowParent(ctx, tx, run.id)
		if err != nil {
			return err
		}
	}
	if err = s.commitWorkflowPlaces(ctx, tx); err == nil && parent != "" {
		s.workflows.wakeRun(parent)
	}
	return err
}
