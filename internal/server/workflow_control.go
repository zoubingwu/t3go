package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/google/uuid"

	"t3go/internal/workflows"
)

var errWorkflowExecution = errors.New("workflow action requires the execution engine")

func (s *Server) workflowControl(ctx context.Context, action string, args object, defs map[string]workflows.Definition) (object, error) {
	id := rawString(args, "runId")
	if action == "start" {
		name := rawString(args, "workflow")
		var registered bool
		for _, d := range defs {
			if d.Summary.Name == name {
				registered = true
				break
			}
		}
		if !registered {
			return nil, workflowError("No workflow named " + name + " is registered.")
		}
		err := s.exportReaders.QueryRowContext(ctx, "SELECT run_id FROM workflow_runs WHERE workflow=? AND idempotency_key=? AND ended_at IS NOT NULL", name, rawString(args, "idempotencyKey")).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, errWorkflowExecution
		}
		if err != nil {
			return nil, err
		}
		return s.workflowRun(ctx, id)
	}
	if action == "resume" || action == "cancel" || action == "withdraw" {
		var tag string
		var ended bool
		err := s.exportReaders.QueryRowContext(ctx, "SELECT engine_tag,ended_at IS NOT NULL FROM workflow_runs WHERE run_id=?", id).Scan(&tag, &ended)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, workflowError("Workflow run " + id + " was not found.")
		}
		if err != nil {
			return nil, err
		}
		if action == "resume" {
			if _, ok := defs[tag]; !ok {
				return nil, workflowError("No workflow named " + tag + " is registered.")
			}
		}
		if action == "withdraw" {
			var open bool
			err := s.exportReaders.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM workflow_waits WHERE run_id=? AND name=? AND signalled_at IS NULL AND request_json IS NOT NULL)", id, rawString(args, "wait")).Scan(&open)
			if err != nil {
				return nil, err
			}
			if !open {
				result, err := s.workflowRun(ctx, id)
				if err == nil {
					result["withdrawal"] = "not_open"
				}
				return result, err
			}
		} else if ended {
			return s.workflowRun(ctx, id)
		}
	}
	return nil, errWorkflowExecution
}

// The writer transaction serializes wait registration, delivery receipts and buffered retries.
func (s *Server) workflowSignal(ctx context.Context, args object, body []byte, sender string) (object, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	byRun := args["runId"] != nil
	id := rawString(args, "signalId")
	if id == "" {
		id = uuid.NewString()
	}
	checkPool := func(run, name string) error {
		var pool bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM workflow_steps WHERE run_id=? AND name=? AND kind='queue')", run, name).Scan(&pool); err != nil {
			return err
		}
		if pool {
			return workflowError(name + " waits for a place in a pool, and only the pool lets it in.")
		}
		return nil
	}
	if byRun {
		if err := checkPool(rawString(args, "runId"), rawString(args, "wait")); err != nil {
			return nil, err
		}
	}
	var seen bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM workflow_signals WHERE signal_id=?)", id).Scan(&seen); err != nil {
		return nil, err
	}
	if seen {
		return object{"delivery": "delivered"}, nil
	}
	address := []string{"key", rawString(args, "workflow"), rawString(args, "channel")}
	predicate := "workflow=? AND key=?"
	if byRun {
		address = []string{"run", rawString(args, "runId"), rawString(args, "wait")}
		predicate = "run_id=? AND name=?"
	}
	var run, name string
	err = tx.QueryRowContext(ctx, "SELECT run_id,name FROM workflow_waits WHERE "+predicate+" AND signalled_at IS NULL ORDER BY opened_at LIMIT 1", address[1], address[2]).Scan(&run, &name)
	if err == nil {
		if !byRun {
			if err := checkPool(run, name); err != nil {
				return nil, err
			}
		}
		return nil, errWorkflowExecution
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	at := time.Now()
	stamp := object{"answeredAt": iso(at)}
	if sender != "" {
		stamp["answeredBy"] = sender
	}
	value, err := legacyJSONStringify(rawObjectField(rawObjectField(rawObjectField(body, "params"), "arguments"), "value"))
	if err != nil {
		return nil, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO workflow_mail(signal_id,address,value_json,expires_at,sender_json) VALUES(?,?,?,?,?)
	ON CONFLICT(signal_id) DO NOTHING`, id, jsJSON(address), value, iso(at.Add(7*24*time.Hour)), orderedIdentityJSON(stamp, "answeredBy", "answeredAt"))
	if err != nil {
		return nil, err
	}
	return object{"delivery": "buffered"}, tx.Commit()
}

func (s *Server) expireWorkflowSignals() {
	at := now()
	tx, err := s.db.BeginTx(s.ctx, nil)
	if err == nil {
		defer tx.Rollback()
		if _, err = tx.ExecContext(s.ctx, "DELETE FROM workflow_mail WHERE expires_at<=?", at); err == nil {
			_, err = tx.ExecContext(s.ctx, "DELETE FROM workflow_signals WHERE kept_until<=?", at)
		}
		if err == nil {
			err = tx.Commit()
		}
	}
	if err != nil && s.ctx.Err() == nil {
		fmt.Fprintln(os.Stderr, "expire workflow signals:", err)
	}
}
