package server

import (
	"context"
	"encoding/json"
	"time"

	"t3go/internal/workflows"
)

// Replaying scheduleClock reads the original deadline even if the server was down when it elapsed.
func (s *Server) workflowClock(ctx context.Context, id, tag string, op workflows.Operation) error {
	var requested int64
	if err := json.Unmarshal(op.Value, &requested); err != nil {
		return err
	}
	req, due, done, err := s.scheduleWorkflowClock(ctx, id, tag, op.Name, requested)
	if err != nil || done {
		return err
	}
	timer := time.NewTimer(time.Until(time.UnixMilli(due)))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var active bool
	if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM workflow_runs WHERE run_id=? AND ended_at IS NULL)", id).Scan(&active); err != nil || !active {
		return err
	}
	name := "DurableClock/" + op.Name
	exit := object{"_tag": "Success", "value": nil}
	wake, err := (workflowMessage{id, tag, "deferred", name}).request(ctx, tx, jsonValue(object{"name": name, "exit": exit}))
	if err != nil {
		return err
	}
	if err = finishWorkflowMessage(ctx, tx, wake, exit); err != nil {
		return err
	}
	if err = finishWorkflowMessage(ctx, tx, req, nil); err != nil {
		return err
	}
	if err = tx.Commit(); err == nil {
		s.workflows.wakeRun(id)
	}
	return err
}

func (s *Server) scheduleWorkflowClock(ctx context.Context, id, tag, name string, requested int64) (int64, int64, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, false, err
	}
	defer tx.Rollback()
	var active bool
	if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM workflow_runs WHERE run_id=? AND ended_at IS NULL)", id).Scan(&active); err != nil || !active {
		return 0, 0, true, err
	}
	clock := workflowMessage{id, "-/DurableClock", "run", name}
	req, err := clock.request(ctx, tx, jsonValue(object{"name": name, "workflowName": tag, "wakeUp": requested}))
	if err != nil {
		return 0, 0, false, err
	}
	var due int64
	var done bool
	err = tx.QueryRowContext(ctx, `UPDATE cluster_messages SET deliver_at=COALESCE(deliver_at,json_extract(payload,'$.wakeUp'))
 WHERE id=? RETURNING deliver_at,processed`, req).Scan(&due, &done)
	if err != nil {
		return 0, 0, false, err
	}
	return req, due, done, tx.Commit()

}
