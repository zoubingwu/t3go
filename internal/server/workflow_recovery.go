package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"t3go/internal/workflows"
)

type workflowJob struct {
	wakeMu    sync.Mutex
	wake      chan struct{}
	interrupt func()
	cancel    context.CancelFunc
	done      chan struct{}
}

func (s *Server) recoverWorkflowRuns(defs map[string]workflows.Definition) {
	s.recoverWorkflowPlaces()
	defer s.pruneWorkflowHistory()
	defer s.recoverCancelledCleanups(defs)
	rows, err := s.exportReaders.QueryContext(s.ctx, `SELECT run_id,engine_tag,status,input_json,pauses,held,updated_at
	FROM workflow_runs WHERE ended_at IS NULL AND input_json IS NOT NULL AND status IN ('running','paused','waiting')`)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var run workflowExecution
		var pauses int
		var held bool
		var updated string
		if err = rows.Scan(&run.id, &run.tag, &run.status, &run.input, &pauses, &held, &updated); err != nil {
			break
		}
		d, ok := defs[run.tag]
		if !ok {
			continue
		}
		if run.status == "paused" {
			if held || pauses < 1 || pauses > len(d.ResumeAfter) || d.ResumeAfter[pauses-1] == nil {
				continue
			}
			ms, ok := legacyTime(updated)
			if !ok || ms+int64(*d.ResumeAfter[pauses-1]) > time.Now().UnixMilli() {
				continue
			}
			// Only the pause observed by this sweep can be automatically resumed.
			resumed, e := s.unpauseWorkflow(s.ctx, run.id, pauses, updated)
			if e != nil {
				err = e
				break
			}
			if !resumed {
				continue
			}
			s.workflows.runUpdated()
			run.status = "running"
		}
		s.launchWorkflow(run, d)
	}
	if err == nil {
		err = rows.Err()
	}
	if err != nil && s.ctx.Err() == nil {
		fmt.Fprintln(os.Stderr, "recover workflow runs:", err)
	}
}

func (s *Server) changeWorkflowRun(ctx context.Context, action string, args object, defs map[string]workflows.Definition) error {
	run := workflowExecution{id: rawString(args, "runId")}
	err := s.exportReaders.QueryRowContext(ctx, "SELECT engine_tag,status,input_json,ended_at IS NOT NULL FROM workflow_runs WHERE run_id=?", run.id).Scan(&run.tag, &run.status, &run.input, &run.ended)
	if errors.Is(err, sql.ErrNoRows) {
		return workflowError("Workflow run " + run.id + " was not found.")
	}
	if err != nil {
		return err
	}
	d, registered := defs[run.tag]
	if action == "resume" && !registered {
		return workflowError("No workflow named " + run.tag + " is registered.")
	}
	if run.ended {
		return nil
	}
	if action == "cancel" {
		return s.cancelWorkflow(ctx, run.id, args["reason"], defs)
	}
	if run.status == "paused" {
		if value, ok := s.workflows.runs.Load(run.id); ok {
			select {
			case <-value.(*workflowJob).done:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		_, err = s.unpauseWorkflow(ctx, run.id, 0, "")
		if err != nil {
			return err
		}
		s.workflows.runUpdated()
		run.status = "running"
	}
	s.launchWorkflow(run, d)
	return nil
}

func (s *Server) cancelWorkflow(ctx context.Context, id string, reason any, defs map[string]workflows.Definition) error {
	if err := s.ensureWorkflowJournal(ctx); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ids, err := queryIDs(ctx, tx, `WITH RECURSIVE children(id) AS (
		SELECT run_id FROM workflow_runs WHERE run_id=? AND ended_at IS NULL
		UNION SELECT r.run_id FROM workflow_runs r JOIN children c ON c.id=r.parent_run_id WHERE r.ended_at IS NULL
	) SELECT id FROM children`, id)
	if err != nil {
		return err
	}
	at := now()
	parents := map[string]bool{}
	for _, id := range ids {
		if _, err = tx.ExecContext(ctx, `UPDATE workflow_runs SET status='cancelled',detail=?,result_json='null',pauses=0,ended_at=?,updated_at=? WHERE run_id=?`, reason, at, at, id); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE workflow_steps SET status='failed',detail='cancelled',ended_at=?
			WHERE run_id=? AND status='running' AND name!='onEnd'`, at, id); err != nil {
			return err
		}
		req, e := workflowRootMessage(ctx, tx, id)
		if e != nil {
			return e
		}
		if err = finishWorkflowMessage(ctx, tx, req, object{"_tag": "Complete", "exit": object{"_tag": "Failure", "cause": []object{{"_tag": "Interrupt"}}}}); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "DELETE FROM workflow_waits WHERE run_id=?", id); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "DELETE FROM workflow_pool_places WHERE run_id=?", id); err != nil {
			return err
		}
		parent, e := notifyWorkflowParent(ctx, tx, id)
		if e != nil {
			return e
		}
		if parent != "" {
			parents[parent] = true
		}

	}
	if err = s.commitWorkflowPlaces(ctx, tx); err != nil {
		return err
	}
	for p := range parents {
		s.workflows.wakeRun(p)
	}
	for _, id := range ids {
		if value, ok := s.workflows.runs.Load(id); ok {
			value.(*workflowJob).interrupt()
		}
	}
	wait, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	for _, id := range ids {
		var tag string
		if err = s.exportReaders.QueryRowContext(ctx, "SELECT engine_tag FROM workflow_runs WHERE run_id=?", id).Scan(&tag); err != nil {
			return err
		}
		if done := s.launchCancelledCleanup(id, defs[tag]); done != nil {
			select {
			case <-done:
			case <-wait.Done():
			}
		}
	}
	return nil
}

func (s *Server) workflowRPCControl(ctx context.Context, method string, args object) error {
	defs, loaded, err := s.workflowQueryDefinitions()
	if err != nil {
		return err
	}
	if !loaded {
		return workflowError(workflowEmpty)
	}
	return s.changeWorkflowRun(ctx, method, args, defs)
}
