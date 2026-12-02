package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"t3go/internal/workflows"
)

func (s *Server) workflowStepSignal(ctx context.Context, op workflows.Operation) (any, error) {
	var args object
	if err := json.Unmarshal(op.Value, &args); err != nil {
		return nil, err
	}
	switch op.Method {
	case "signal.send":
		defs, _, err := s.workflowQueryDefinitions()
		if err != nil {
			return nil, err
		}
		sig := workflowSignal{args: args, value: rawObjectField(op.Value, "value"), sender: object{"answeredAt": now()}}
		if ttl, ok := args["ttlMs"].(float64); ok {
			ms := int64(ttl)
			sig.ttlMs = &ms
		}
		result, err := s.deliverWorkflowSignal(ctx, sig, defs)
		var failure *rpcFailure
		if errors.As(err, &failure) {
			return object{"failure": failure.Error()}, nil
		}
		return result, err
	case "signal.waits":
		tx, err := s.exportReaders.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		return objects(tx, `SELECT json_object('runId',run_id,'name',name,'token',token,'schema',schema_json)
		FROM workflow_waits WHERE key=? AND signalled_at IS NULL AND (? IS NULL OR workflow=?) ORDER BY opened_at,rowid`, args["channel"], args["workflow"], args["workflow"])
	case "signal.wake":
		id := rawString(args, "runId")
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		var open bool
		err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM workflow_waits WHERE run_id=? AND name=? AND token=? AND signalled_at IS NULL)", id, op.Name, args["token"]).Scan(&open)
		if err != nil || !open {
			return false, err
		}
		woke := json.RawMessage(jsonValue(object{"expired": false, "value": rawObjectField(op.Value, "value")}))
		claimed, err := claimWorkflowWait(ctx, tx, id, op.Name, "", woke)
		if err != nil {
			return false, err
		}
		if err = tx.Commit(); err != nil {
			return false, err
		}
		if claimed {
			s.workflows.wakeRun(id)
		}
		return claimed, nil
	default:
		return nil, fmt.Errorf("unknown workflow signal %q", op.Method)
	}
}
