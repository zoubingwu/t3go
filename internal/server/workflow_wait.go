package server

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"t3go/internal/workflows"
)

func workflowResultPreview(full string) string {
	if prefix := utf16Prefix(full, 8000); len(prefix) != len(full) {
		return jsJSON(prefix + "…")
	}
	return full
}

const workflowResumeStatus = `WITH pending AS (SELECT CASE WHEN kind IN ('agent','sleep') THEN kind||' '||name
  WHEN kind='queue' THEN 'queue '||COALESCE(detail,name) ELSE name END AS detail FROM workflow_steps
  WHERE run_id=? AND status='running' AND kind IN ('wait','ask','agent','sleep','queue') ORDER BY started_at,rowid LIMIT 1)
  UPDATE workflow_runs SET status=CASE WHEN EXISTS(SELECT 1 FROM pending) THEN 'waiting' ELSE 'running' END,
  detail=(SELECT detail FROM pending),updated_at=? WHERE run_id=? AND status!='paused' AND ended_at IS NULL`

func workflowWaitOperation(ctx context.Context, tx *sql.Tx, id string, op workflows.Operation, at string) (any, error) {
	var v object
	var str *string
	switch op.Method {
	case "wait.open", "wait.deliver", "wait.next":
		if err := json.Unmarshal(op.Value, &v); err != nil {
			return nil, err
		}
	case "wait.reopen", "wait.detail", "wait.status", "wait.end":
		if len(op.Value) > 0 {
			if err := json.Unmarshal(op.Value, &str); err != nil {
				return nil, err
			}
		}
	}
	exec := func(q string, args ...any) (any, error) { _, err := tx.ExecContext(ctx, q, args...); return nil, err }
	switch op.Method {
	case "wait.open":
		return exec(`INSERT INTO workflow_waits(run_id,name,workflow,token,key,schema_json,request_json,watch_json,deadline,opened_at)
  VALUES(?,?,?,?,?,?,?,?,?,?) ON CONFLICT(run_id,name) DO NOTHING`, id, op.Name, v["workflow"], v["token"], v["key"], v["schemaJson"], v["requestJson"], v["watchJson"], v["deadline"], at)
	case "wait.reopen":
		return exec("UPDATE workflow_waits SET token=?,signalled_at=NULL,woke_json=NULL WHERE run_id=? AND name=?", str, id, op.Name)
	case "wait.close":
		return exec("DELETE FROM workflow_waits WHERE run_id=? AND name=?", id, op.Name)
	case "wait.status":
		return exec("UPDATE workflow_runs SET status=?,detail=?,updated_at=? WHERE run_id=? AND status!='paused'", op.Name, str, at, id)
	case "wait.detail":
		return exec("UPDATE workflow_steps SET detail=? WHERE run_id=? AND name=?", str, id, op.Name)
	case "wait.end":
		return exec("UPDATE workflow_steps SET status='completed',ended_at=?,detail=? WHERE run_id=? AND name=?", at, str, id, op.Name)
	case "wait.result":
		return exec("UPDATE workflow_steps SET result_json=?,said=NULL WHERE run_id=? AND name=?", workflowResultPreview(string(op.Value)), id, op.Name)
	case "wait.resume":
		return exec(workflowResumeStatus, id, at, id)
	case "wait.next":
		return nextWorkflowMail(ctx, tx, v, at)
	case "wait.deleteMail":
		return exec("DELETE FROM workflow_mail WHERE signal_id=?", op.Name)
	case "wait.deliver":
		signal := rawString(v, "signalId")
		var spent, available bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM workflow_signals WHERE signal_id=?),
  EXISTS(SELECT 1 FROM workflow_mail WHERE signal_id=? AND expires_at>?)`, signal, signal, at).Scan(&spent, &available)
		if err != nil {
			return nil, err
		}
		if spent {
			_, err = tx.ExecContext(ctx, "DELETE FROM workflow_mail WHERE signal_id=?", signal)
		}
		if spent || !available {
			return "gone", err
		}
		taken, err := claimWorkflowWait(ctx, tx, id, op.Name, signal, rawObjectField(op.Value, "woke"))
		if err != nil || !taken {
			return "claimed", err
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM workflow_mail WHERE signal_id=?", signal)
		return "delivered", err
	default:
		return nil, fmt.Errorf("unknown workflow operation %q", op.Method)
	}
}

func nextWorkflowMail(ctx context.Context, tx *sql.Tx, v object, at string) (any, error) {
	addresses, _ := v["addresses"].([]any)
	for _, address := range addresses {
		a := asObject(address)
		key := []any{"key", a["workflow"], a["channel"]}
		if a["runId"] != nil {
			key = []any{"run", a["runId"], a["wait"]}
		}
		var signal, value string
		var sender []byte
		err := tx.QueryRowContext(ctx, `SELECT signal_id,value_json,sender_json FROM workflow_mail WHERE address=? AND expires_at>?
  AND signal_id NOT IN (SELECT value FROM json_each(?)) ORDER BY rowid LIMIT 1`, jsJSON(key), at, jsJSON(v["passed"])).Scan(&signal, &value, &sender)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		return object{"signalId": signal, "valueJson": value, "address": a, "sender": json.RawMessage(sender)}, nil
	}
	return nil, nil
}

// A visible claim and its durable wake share a transaction, including across server restarts.
func claimWorkflowWait(ctx context.Context, tx *sql.Tx, id, name, signal string, woke json.RawMessage) (bool, error) {
	at := time.Now()
	var token string
	err := tx.QueryRowContext(ctx, "UPDATE workflow_waits SET signalled_at=?,woke_json=? WHERE run_id=? AND name=? AND signalled_at IS NULL RETURNING token", iso(at), string(woke), id, name).Scan(&token)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if signal != "" {
		_, err = tx.ExecContext(ctx, `INSERT INTO workflow_signals(signal_id,kept_until) VALUES(?,MAX(?,COALESCE((SELECT expires_at FROM workflow_mail WHERE signal_id=?),'')))`, signal, iso(at.Add(7*24*time.Hour)), signal)
		if err != nil {
			return false, err
		}
	}
	return true, journalWorkflowWake(ctx, tx, id, token, woke)
}

func journalWorkflowWake(ctx context.Context, tx *sql.Tx, id, token string, woke json.RawMessage) error {
	bytes, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(token, "="))
	if err != nil {
		return err
	}
	var fields []string
	if err = json.Unmarshal(bytes, &fields); err != nil {
		return err
	}
	if len(fields) != 3 || fields[1] != id {
		return errors.New("invalid workflow wait token")
	}
	msg := workflowMessage{id, fields[0], "deferred", fields[2]}
	exit := object{"_tag": "Success", "value": woke}
	req, err := msg.request(ctx, tx, jsonValue(object{"name": fields[2], "exit": exit}))
	if err != nil {
		return err
	}
	var done bool
	if err = tx.QueryRowContext(ctx, "SELECT last_reply_id IS NOT NULL FROM cluster_messages WHERE id=?", req).Scan(&done); err != nil || done {
		return err
	}
	return finishWorkflowMessage(ctx, tx, req, exit)
}

func (w *workflowCatalog) wakeRun(id string) {
	if job, ok := w.runs.Load(id); ok {
		j := job.(*workflowJob)
		j.wakeMu.Lock()
		close(j.wake)
		j.wake = make(chan struct{})
		j.wakeMu.Unlock()
	}
	w.runUpdated()
}

func (s *Server) awaitWorkflowWake(ctx context.Context, id, tag, name string) (any, error) {
	entry, ok := s.workflows.runs.Load(id)
	if !ok {
		return nil, errors.New("workflow run has ended")
	}
	job := entry.(*workflowJob)
	key := (workflowMessage{id, tag, "deferred", name}).messageID()
	for {
		job.wakeMu.Lock()
		changed := job.wake
		job.wakeMu.Unlock()
		var payload []byte
		err := s.exportReaders.QueryRowContext(ctx, `SELECT m.payload FROM cluster_messages m JOIN workflow_runs r ON r.run_id=m.entity_id
  WHERE m.message_id=? AND r.status!='paused'`, key).Scan(&payload)
		if err == nil {
			return json.RawMessage(rawObjectField(rawObjectField(payload, "exit"), "value")), nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-changed:
		}
	}
}

// On startup a release database can contain a claim made just before its wake was persisted.
func (s *Server) recoverWorkflowWaits() {
	ctx := s.ctx
	rows, err := s.exportReaders.QueryContext(ctx, `SELECT w.run_id,w.name,w.token FROM workflow_waits w JOIN workflow_runs r USING(run_id)
 WHERE r.ended_at IS NULL AND ((w.signalled_at IS NULL AND w.deadline<=?) OR w.woke_json IS NOT NULL)`, now())
	if err != nil {
		return
	}
	type wait struct{ id, name, token string }
	var due []wait
	for rows.Next() {
		var w wait
		if err = rows.Scan(&w.id, &w.name, &w.token); err != nil {
			break
		}
		due = append(due, w)
	}
	rows.Close()
	if err != nil || len(due) == 0 {
		return
	}
	if err = s.ensureWorkflowJournal(ctx); err != nil {
		return
	}
	for _, w := range due {
		err = s.recoverWorkflowWake(ctx, w.id, w.name, w.token)
		if err != nil && ctx.Err() == nil {
			fmt.Fprintln(os.Stderr, "recover workflow wait:", err)
		}
	}
}

func (s *Server) recoverWorkflowWake(ctx context.Context, id, name, token string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var woke []byte
	err = tx.QueryRowContext(ctx, `SELECT woke_json FROM workflow_waits WHERE run_id=? AND name=? AND token=? AND (woke_json IS NOT NULL OR deadline<=?)`, id, name, token, now()).Scan(&woke)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if woke == nil {
		_, err = claimWorkflowWait(ctx, tx, id, name, "", json.RawMessage(`{"expired":true,"value":null}`))
	} else {
		err = journalWorkflowWake(ctx, tx, id, token, woke)
	}
	if err != nil {
		return err
	}
	err = tx.Commit()
	if err == nil {
		s.workflows.wakeRun(id)
	}
	return err
}

// The wait may have closed or reopened while its value was being checked outside the writer.
func (s *Server) wakeWorkflowToken(ctx context.Context, id, name, token string, value json.RawMessage) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var open bool
	err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM workflow_waits WHERE run_id=? AND name=? AND token=? AND signalled_at IS NULL)", id, name, token).Scan(&open)
	if err != nil || !open {
		return false, err
	}
	woke := json.RawMessage(jsonValue(object{"expired": false, "value": value}))
	claimed, err := claimWorkflowWait(ctx, tx, id, name, "", woke)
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
}
