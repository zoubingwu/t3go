package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/google/uuid"

	"t3go/internal/workflows"
)

func (s *Server) workflowControl(ctx context.Context, action string, args object, defs map[string]workflows.Definition, sender string) (object, error) {
	id := rawString(args, "runId")
	switch action {
	case "start":
		return s.startWorkflow(ctx, args, defs)
	case "resume", "cancel":
		if err := s.changeWorkflowRun(ctx, action, args, defs); err != nil {
			return nil, err
		}
		return s.workflowRun(ctx, id)
	case "withdraw":
		return s.withdrawWorkflowQuestion(ctx, args, sender)
	default:
		return nil, fmt.Errorf("unknown workflow action %q", action)
	}
}

func (s *Server) withdrawWorkflowQuestion(ctx context.Context, args object, sender string) (object, error) {
	id, name := rawString(args, "runId"), rawString(args, "wait")
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var exists, open bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM workflow_runs WHERE run_id=?),
 EXISTS(SELECT 1 FROM workflow_waits WHERE run_id=? AND name=? AND request_json IS NOT NULL AND signalled_at IS NULL)`, id, id, name).Scan(&exists, &open)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, workflowError("Workflow run " + id + " was not found.")
	}
	outcome := "not_open"
	if open {
		if sender == "" {
			sender = "a person"
		}
		woke := object{"expired": true, "value": nil, "withdrawn": object{"by": sender, "reason": args["reason"]}}
		if _, err = claimWorkflowWait(ctx, tx, id, name, "", json.RawMessage(jsonValue(woke))); err != nil {
			return nil, err
		}
		outcome = "withdrawn"
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	if open {
		s.workflows.wakeRun(id)
	}
	result, err := s.workflowRun(ctx, id)
	if err == nil {
		result["withdrawal"] = outcome
	}
	return result, err
}

type workflowSignal struct {
	args   object
	value  json.RawMessage
	sender object
	answer bool
	ttlMs  *int64
}
type workflowSignalWait struct {
	Run, Name, Tag, Token, Schema string
	Request, Sender               []byte
}
type checkedWorkflowSignal struct {
	Token, Sender string
	Woke          json.RawMessage
	Problem       string
}

func (s *Server) deliverWorkflowSignal(ctx context.Context, sig workflowSignal, defs map[string]workflows.Definition) (object, error) {
	id := rawString(sig.args, "signalId")
	if id == "" {
		id = uuid.NewString()
	}
	checked := checkedWorkflowSignal{}
	for {
		delivery, wait, err := s.routeWorkflowSignal(ctx, id, sig, checked)
		if err != nil {
			return nil, err
		}
		if wait == nil {
			if delivery == "duplicate" {
				return object{"delivery": "delivered", "alreadyDelivered": true}, nil
			}
			return object{"delivery": delivery}, nil
		}
		module := defs[wait.Tag].Module
		if module == nil {
			for _, d := range defs {
				if d.Module != nil {
					module = d.Module
					break
				}
			}
		}
		if module == nil || !module.Retain() {
			return nil, workflowError("No workflow named " + wait.Tag + " is registered.")
		}
		checked = checkedWorkflowSignal{Token: wait.Token, Sender: string(wait.Sender)}
		request := object{"op": "signal", "input": sig.value, "sender": json.RawMessage(wait.Sender), "wait": object{"name": wait.Name, "request": json.RawMessage(wait.Request), "schema": wait.Schema}}
		err = module.Call(ctx, request, &checked, nil, nil)
		module.Release()
		if err != nil {
			return nil, err
		}
	}
}

// Validate authored schemas outside the writer transaction. Recheck the token and the first
// sender on reentry so a concurrent answer or a newly opened wait cannot steal the claim.
func (s *Server) routeWorkflowSignal(ctx context.Context, id string, sig workflowSignal, checked checkedWorkflowSignal) (string, *workflowSignalWait, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", nil, err
	}
	defer tx.Rollback()
	args := sig.args
	byRun := args["runId"] != nil
	address := []string{"key", rawString(args, "workflow"), rawString(args, "channel")}
	predicate := "w.workflow=? AND w.key=?"
	if byRun {
		address = []string{"run", rawString(args, "runId"), rawString(args, "wait")}
		predicate = "w.run_id=? AND w.name=?"
		var pool bool
		err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM workflow_steps WHERE run_id=? AND name=? AND kind='queue')", address[1], address[2]).Scan(&pool)
		if err != nil {
			return "", nil, err
		}
		if pool && !sig.answer {
			return "", nil, poolSignalError(address[2])
		}
	}
	var w workflowSignalWait
	var pool bool
	err = tx.QueryRowContext(ctx, `SELECT w.run_id,w.name,r.engine_tag,w.token,w.schema_json,w.request_json,
 EXISTS(SELECT 1 FROM workflow_steps st WHERE st.run_id=w.run_id AND st.name=w.name AND st.kind='queue')
 FROM workflow_waits w JOIN workflow_runs r ON r.run_id=w.run_id WHERE `+predicate+" AND signalled_at IS NULL ORDER BY opened_at,w.rowid LIMIT 1", address[1], address[2]).Scan(&w.Run, &w.Name, &w.Tag, &w.Token, &w.Schema, &w.Request, &pool)
	open := err == nil
	if !open && !errors.Is(err, sql.ErrNoRows) {
		return "", nil, err
	}
	if sig.answer {
		if !open || w.Request == nil {
			return "delivered", nil, nil
		}
		id = "answer:" + w.Token
	}
	var seen bool
	if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM workflow_signals WHERE signal_id=?)", id).Scan(&seen); err != nil {
		return "", nil, err
	}
	if seen {
		return "duplicate", nil, nil
	}
	stamp := orderedIdentityJSON(sig.sender, "answeredBy", "answeredBySession", "answeredAt")
	if open {
		if pool {
			return "", nil, poolSignalError(w.Name)
		}
		err = tx.QueryRowContext(ctx, "SELECT COALESCE((SELECT sender_json FROM workflow_mail WHERE signal_id=?),?)", id, stamp).Scan(&w.Sender)
		if err != nil {
			return "", nil, err
		}
		if checked.Token != w.Token || checked.Sender != string(w.Sender) {
			return "", &w, nil
		}
		if checked.Problem != "" {
			return "", nil, workflowError(checked.Problem)
		}
		if _, err = claimWorkflowWait(ctx, tx, w.Run, w.Name, id, checked.Woke); err != nil {
			return "", nil, err
		}
		if err = tx.Commit(); err != nil {
			return "", nil, err
		}
		s.workflows.wakeRun(w.Run)
		return "delivered", nil, nil
	}
	expires := time.Now().Add(7 * 24 * time.Hour)
	if sig.ttlMs != nil {
		expires = time.UnixMilli(time.Now().UnixMilli() + *sig.ttlMs)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO workflow_mail(signal_id,address,value_json,expires_at,sender_json) VALUES(?,?,?,?,?)
 ON CONFLICT(signal_id) DO NOTHING`, id, jsJSON(address), string(sig.value), iso(expires), stamp)
	if err != nil {
		return "", nil, err
	}
	return "buffered", nil, tx.Commit()
}

func poolSignalError(name string) error {
	return workflowError(name + " waits for a place in a pool, and only the pool lets it in.")
}
func (s *Server) expireWorkflowSignals() {
	s.recoverWorkflowWaits()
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

func (c *socket) answerWorkflow(ctx context.Context, args object) error {
	defs, loaded, err := c.workflowQueryDefinitions()
	if err != nil {
		return err
	}
	if !loaded {
		return workflowError(workflowEmpty)
	}
	value := object{"choice": args["choice"]}
	if args["reason"] != nil {
		value["reason"] = args["reason"]
	}
	stamp := object{"answeredAt": now(), "answeredBy": c.clientSessionLabel(ctx), "answeredBySession": c.session.ID}
	_, err = c.deliverWorkflowSignal(ctx, workflowSignal{args: object{"runId": args["runId"], "wait": args["name"]}, value: json.RawMessage(jsonValue(value)), sender: stamp, answer: true}, defs)
	return err
}
