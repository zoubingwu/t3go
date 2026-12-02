package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"time"
)

func (s *Server) pruneWorkflowHistory() {
	ctx := s.ctx
	if err := s.ensureWorkflowJournal(ctx); err != nil {
		return
	}
	kept := 500
	if settings, err := readSettingsData(s.settingsPath()); err == nil {
		if n, ok := settings["workflowSkippedRunsKept"].(float64); ok && n >= 0 && n <= 10000 && float64(int(n)) == n {
			kept = int(n)
		}
	}
	if err := s.pruneWorkflowRows(ctx, kept); err != nil && ctx.Err() == nil {
		fmt.Fprintln(os.Stderr, "prune workflow history:", err)
	}
}

func (s *Server) pruneWorkflowRows(ctx context.Context, kept int) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ids, err := queryIDs(ctx, tx, `SELECT r.run_id FROM workflow_runs r WHERE r.ended_at<? AND r.engine_pruned_at IS NULL
		AND NOT EXISTS (SELECT 1 FROM workflow_steps s WHERE s.run_id=r.run_id AND s.status='running')
		ORDER BY r.ended_at LIMIT 100`, iso(time.Now().Add(-time.Hour)))
	if err != nil {
		return err
	}
	if len(ids) > 0 {
		// Delete only the run's own messages and clocks. Other cluster entities can share its ID.
		raw := jsonValue(ids)
		const owned = `(entity_id,entity_type) IN (
			SELECT run_id,'Workflow/'||engine_tag FROM workflow_runs WHERE run_id IN (SELECT value FROM json_each(?))
			UNION ALL SELECT value,'Workflow/-/DurableClock' FROM json_each(?))`
		if _, err = tx.ExecContext(ctx, "DELETE FROM cluster_replies WHERE request_id IN (SELECT id FROM cluster_messages WHERE "+owned+")", raw, raw); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "DELETE FROM cluster_messages WHERE "+owned, raw, raw); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE workflow_runs SET engine_pruned_at=? WHERE run_id IN (SELECT value FROM json_each(?))", now(), raw); err != nil {
			return err
		}
	}
	names, err := queryIDs(ctx, tx, "SELECT DISTINCT workflow FROM workflow_runs INDEXED BY workflow_runs_skipped WHERE status='skipped' AND parent_run_id IS NULL")
	if err != nil {
		return err
	}
	remaining := 500
	for _, name := range names {
		if remaining == 0 {
			break
		}
		removed, err := pruneSkippedWorkflow(ctx, tx, name, kept, remaining)
		if err != nil {
			return err
		}
		remaining -= removed
	}
	if err = tx.Commit(); err == nil && remaining < 500 {
		s.workflows.runUpdated()
	}
	return err
}

func pruneSkippedWorkflow(ctx context.Context, tx *sql.Tx, name string, kept, limit int) (int, error) {
	const skipped = ` FROM workflow_runs AS r INDEXED BY workflow_runs_skipped WHERE workflow=? AND status='skipped' AND parent_run_id IS NULL `
	bound := "\U0010ffff"
	var last int64
	if kept > 0 {
		err := tx.QueryRowContext(ctx, "SELECT started_at,rowid"+skipped+"ORDER BY started_at DESC,rowid DESC LIMIT 1 OFFSET ?", name, kept-1).Scan(&bound, &last)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil
		}
		if err != nil {
			return 0, err
		}
	}
	ids, err := queryIDs(ctx, tx, "SELECT run_id"+skipped+`AND (started_at,rowid)<(?,?) AND ended_at IS NOT NULL AND engine_pruned_at IS NOT NULL
		AND NOT EXISTS(SELECT 1 FROM workflow_runs c WHERE c.parent_run_id=r.run_id) ORDER BY started_at,rowid LIMIT ?`, name, bound, last, limit)
	if err != nil || len(ids) == 0 {
		return 0, err
	}
	raw := jsonValue(ids)
	for _, table := range []string{"workflow_steps", "workflow_marks", "workflow_run_references", "workflow_runs"} {
		if _, err = tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE run_id IN (SELECT value FROM json_each(?))", raw); err != nil {
			return 0, err
		}
	}
	return len(ids), nil
}
