package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"t3go/internal/workflows"
)

type workflowStoreConnection interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

type workflowEntry struct {
	Key       string `json:"key"`
	ValueJSON string `json:"valueJson"`
}

func workflowEntries(ctx context.Context, conn workflowStoreConnection, prefix string) ([]workflowEntry, error) {
	rows, err := conn.QueryContext(ctx, "SELECT key,value_json FROM workflow_store WHERE key>=? AND key<? ORDER BY key", prefix, prefix+"\U0010ffff")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	entries := []workflowEntry{}
	for rows.Next() {
		var entry workflowEntry
		if err = rows.Scan(&entry.Key, &entry.ValueJSON); err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}

const setWorkflowEntry = `INSERT INTO workflow_store(key,value_json,updated_at) VALUES(?,?,?)
	ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json,updated_at=excluded.updated_at`

type workflowStoreTx struct {
	tx        *sql.Tx
	savepoint string
}

func (s *Server) workflowHandler(id, tag string) workflows.Handler {
	// Handles are scoped to this script invocation. Cancelling the invocation rolls back its open transactions.
	var handles sync.Map
	var next atomic.Uint64
	return func(ctx context.Context, op workflows.Operation) (any, error) {
		method, kv := strings.CutPrefix(op.Method, "store.")
		if !kv {
			return s.workflowOperation(ctx, id, tag, op)
		}
		var scope workflowStoreTx
		var conn workflowStoreConnection = s.db
		if op.Transaction != 0 {
			entry, ok := handles.Load(op.Transaction)
			if !ok {
				return nil, errors.New("workflow store transaction has ended")
			}
			scope = entry.(workflowStoreTx)
			conn = scope.tx
		}
		switch method {
		case "begin":
			handle := next.Add(1)
			var err error
			if scope.tx == nil {
				scope.tx, err = s.db.BeginTx(ctx, nil)
			} else {
				scope.savepoint = "workflow_" + strconv.FormatUint(handle, 10)
				_, err = scope.tx.ExecContext(ctx, "SAVEPOINT "+scope.savepoint)
			}
			if err != nil {
				return nil, err
			}
			handles.Store(handle, scope)
			return handle, nil
		case "commit", "rollback":
			if scope.tx == nil {
				return nil, errors.New("missing workflow store transaction")
			}
			handles.Delete(op.Transaction)
			if scope.savepoint != "" {
				if method == "rollback" {
					if _, err := conn.ExecContext(ctx, "ROLLBACK TO "+scope.savepoint); err != nil {
						return nil, err
					}
				}
				_, err := conn.ExecContext(ctx, "RELEASE "+scope.savepoint)
				return nil, err
			}
			if method == "commit" {
				return nil, scope.tx.Commit()
			}
			return nil, scope.tx.Rollback()
		case "get":
			var raw string
			err := conn.QueryRowContext(ctx, "SELECT value_json FROM workflow_store WHERE key=?", op.Name).Scan(&raw)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, nil
			}
			return raw, err
		case "set":
			var raw string
			if err := json.Unmarshal(op.Value, &raw); err != nil {
				return nil, err
			}
			_, err := conn.ExecContext(ctx, setWorkflowEntry, op.Name, raw, now())
			return nil, err
		case "delete":
			_, err := conn.ExecContext(ctx, "DELETE FROM workflow_store WHERE key=?", op.Name)
			return nil, err
		case "list":
			return workflowEntries(ctx, conn, op.Name)
		}
		return nil, fmt.Errorf("unknown workflow store operation %q", method)
	}
}
