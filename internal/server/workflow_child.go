package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"t3go/internal/workflows"
)

func (s *Server) workflowRunOperation(ctx context.Context, owner string, op workflows.Operation) (any, error) {
	var args object
	if len(op.Value) > 0 {
		if err := json.Unmarshal(op.Value, &args); err != nil {
			return nil, err
		}
	}
	if op.Method == "runs.list" {
		return s.authoredWorkflowRuns(ctx, args)
	}
	defs, _, err := s.workflowQueryDefinitions()
	if err != nil {
		return nil, err
	}
	target := op.Name
	var value any
	switch op.Method {
	case "runs.start":
		var options workflowStartOptions
		if err = json.Unmarshal(op.Value, &options); err != nil {
			return nil, err
		}
		if options.Parent != nil && options.Parent.RunID != owner {
			return nil, errors.New("invalid invoking run")
		}
		args["workflow"] = target
		var id string
		id, err = s.startWorkflowID(ctx, args, defs, options)
		value = object{"runId": id}
	case "runs.cancel":
		args["runId"] = target
		err = s.changeWorkflowRun(ctx, "cancel", args, defs)
	case "runs.withdraw":
		args["runId"] = target
		var result object
		result, err = s.withdrawWorkflowQuestion(ctx, args, "run "+owner)
		value = result["withdrawal"]
	default:
		return nil, fmt.Errorf("unknown workflow operation %q", op.Method)
	}
	var expected *rpcFailure
	if errors.As(err, &expected) {
		return object{"failure": expected.Error()}, nil
	}
	return value, err
}

func (s *Server) authoredWorkflowRuns(ctx context.Context, filter object) ([]object, error) {
	where := []string{"1=1"}
	var args []any
	add := func(predicate string, values ...any) {
		where = append(where, predicate)
		args = append(args, values...)
	}
	for _, col := range []string{"workflow", "status"} {
		if v, ok := filter[col]; ok {
			add(col+"=?", v)
		}
	}
	if v, ok := filter["keyPrefix"].(string); ok {
		add("idempotency_key>=? AND idempotency_key<?", v, v+"\U0010ffff")
	}
	if v, ok := filter["tag"]; ok {
		add("EXISTS(SELECT 1 FROM json_each(r.tags_json) WHERE value=?)", v)
	}
	if v, ok := filter["kind"]; ok {
		add("EXISTS(SELECT 1 FROM workflow_waits w WHERE w.run_id=r.run_id AND signalled_at IS NULL AND json_extract(request_json,'$.kind')=?)", v)
	}
	switch v := filter["subject"].(type) {
	case string:
		add("(subject_key=? OR subject_url=?)", v, v)
	case object:
		add("subject_kind=? AND subject_key=?", v["kind"], v["key"])
	}
	tx, err := s.exportReaders.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	return objects(tx, `SELECT json_object('id',run_id,'workflow',workflow,'key',idempotency_key,'title',title,'status',status,'detail',detail,
	'tags',json(tags_json),'subject',json(subject_json),'startedAt',started_at,'endedAt',ended_at)
	FROM workflow_runs r WHERE `+strings.Join(where, " AND ")+" ORDER BY started_at DESC,rowid DESC LIMIT 500", args...)
}

func workflowTriggerReference(ctx context.Context, tx *sql.Tx, id string, subject object) (string, *string, error) {
	title := utf16Prefix(rawString(subject, "title"), 300)
	kind, key := subject["kind"], subject["key"]
	var url *string
	err := tx.QueryRowContext(ctx, `INSERT INTO workflow_run_references(run_id,kind,key,address_json,title,url,state,steps_json,origin,noted_at)
	VALUES(?,?,?,?,?,?,?,'[]','trigger',?)
	ON CONFLICT(run_id,kind,key) DO UPDATE SET address_json=excluded.address_json,
	title=coalesce(nullif(excluded.title,''),title),url=coalesce(excluded.url,url),state=coalesce(excluded.state,state)
	RETURNING title,url`, id, kind, key, jsonValue(subject["address"]), title, subject["url"], subject["state"], now()).Scan(&title, &url)
	return title, url, err
}

func workflowSubject(ctx context.Context, tx *sql.Tx, id string, subject object) error {
	title, url, err := workflowTriggerReference(ctx, tx, id, subject)
	if err != nil {
		return err
	}
	kind, key := subject["kind"], subject["key"]
	kept := object{"kind": kind, "key": key, "address": subject["address"], "title": utf16Prefix(title, 200), "url": url}
	_, err = tx.ExecContext(ctx, "UPDATE workflow_runs SET subject_kind=?,subject_key=?,subject_url=?,subject_json=? WHERE run_id=?", kind, key, url, jsonValue(kept), id)
	return err
}

// A child can finish while its parent is still journaling the start step. Buffer the outcome
// under the same signal ID that would be used to wake an already-open wait.
func notifyWorkflowParent(ctx context.Context, tx *sql.Tx, id string) (string, error) {
	var parent, name, reason *string
	var status string
	var result []byte
	err := tx.QueryRowContext(ctx, `SELECT parent_run_id,parent_wait,status,detail,result_json FROM workflow_runs WHERE run_id=? AND ended_at IS NOT NULL`, id).Scan(&parent, &name, &status, &reason, &result)
	if err != nil || parent == nil || name == nil {
		return "", err
	}
	signal := id + "/ended"
	var seen bool
	if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM workflow_signals WHERE signal_id=?)", signal).Scan(&seen); err != nil || seen {
		return "", err
	}
	end := object{"outcome": status, "value": json.RawMessage(result)}
	if reason != nil {
		end["reason"] = *reason
	}
	woke := json.RawMessage(jsonValue(object{"expired": false, "value": end}))
	claimed, err := claimWorkflowWait(ctx, tx, *parent, *name, signal, woke)
	if err != nil {
		return "", err
	}
	if claimed {
		return *parent, nil
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO workflow_mail(signal_id,address,value_json,expires_at,sender_json) VALUES(?,?,?,?,?) ON CONFLICT DO NOTHING`,
		signal, jsJSON([]string{"run", *parent, *name}), jsonValue(end), iso(time.Now().Add(7*24*time.Hour)), jsonValue(object{"answeredAt": now()}))
	return "", err
}

// A database handed over by another server can contain an interrupted cancel or notification.
func (s *Server) recoverWorkflowChildren(ctx context.Context, defs map[string]workflows.Definition) error {
	orphans, err := queryIDs(ctx, s.exportReaders, `SELECT c.run_id FROM workflow_runs c JOIN workflow_runs p ON p.run_id=c.parent_run_id WHERE c.ended_at IS NULL AND p.status='cancelled'`)
	if err != nil {
		return err
	}
	for _, id := range orphans {
		if err = s.cancelWorkflow(ctx, id, "the run that invoked it was cancelled", defs); err != nil {
			return err
		}
	}
	const untold = `SELECT c.run_id FROM workflow_waits w CROSS JOIN workflow_runs c ON c.parent_run_id=w.run_id AND c.parent_wait=w.name WHERE w.signalled_at IS NULL AND c.ended_at IS NOT NULL`
	ids, err := queryIDs(ctx, s.exportReaders, untold)
	if err != nil || len(ids) == 0 {
		return err
	}
	if err = s.ensureWorkflowJournal(ctx); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var wakes []string
	for _, id := range ids {
		parent, err := notifyWorkflowParent(ctx, tx, id)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if parent != "" {
			wakes = append(wakes, parent)
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	for _, parent := range wakes {
		s.workflows.wakeRun(parent)
	}
	return nil
}
