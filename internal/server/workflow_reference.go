package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
)

func saveWorkflowReference(ctx context.Context, tx *sql.Tx, id string, step *string, subject object) (string, *string, error) {
	title := utf16Prefix(rawString(subject, "title"), 300)
	kind, key := subject["kind"], subject["key"]
	var url *string
	err := tx.QueryRowContext(ctx, `INSERT INTO workflow_run_references(run_id,kind,key,address_json,title,url,state,steps_json,origin,noted_at)
	VALUES(?1,?2,?3,?4,?5,?6,?7,CASE WHEN ?8 IS NULL THEN '[]' ELSE json_array(?8) END,CASE WHEN ?8 IS NULL THEN 'trigger' ELSE 'step' END,?9)
	ON CONFLICT(run_id,kind,key) DO UPDATE SET address_json=excluded.address_json,
	title=coalesce(nullif(excluded.title,''),title),url=coalesce(excluded.url,url),state=coalesce(excluded.state,state),
 steps_json=CASE WHEN ?8 IS NULL OR EXISTS(SELECT 1 FROM json_each(steps_json) WHERE value=?8)
 THEN steps_json ELSE json_insert(steps_json,'$[#]',?8) END
	WHERE ?8 IS NULL OR address_json!=excluded.address_json
 OR (excluded.title!='' AND title!=excluded.title) OR (excluded.url IS NOT NULL AND url IS NOT excluded.url)
 OR (excluded.state IS NOT NULL AND state IS NOT excluded.state) OR NOT EXISTS(SELECT 1 FROM json_each(steps_json) WHERE value=?8)
 RETURNING title,url`, id, kind, key, jsonValue(subject["address"]), title, subject["url"], subject["state"], step, now()).Scan(&title, &url)
	return title, url, err
}

func workflowSubject(ctx context.Context, tx *sql.Tx, id string, subject object) error {
	title, url, err := saveWorkflowReference(ctx, tx, id, nil, subject)
	if err != nil {
		return err
	}
	kind, key := subject["kind"], subject["key"]
	kept := object{"kind": kind, "key": key, "address": subject["address"], "title": utf16Prefix(title, 200), "url": url}
	_, err = tx.ExecContext(ctx, "UPDATE workflow_runs SET subject_kind=?,subject_key=?,subject_url=?,subject_json=? WHERE run_id=?", kind, key, url, jsonValue(kept), id)
	return err
}

// Recording the object a step touched is best effort. A diagnostic failure must not retry a GitHub write.
func (s *Server) noteWorkflowStepReference(ctx context.Context, id, step string, reference object) {
	err := s.writeWorkflowStepReference(ctx, id, step, reference)
	if err != nil && ctx.Err() == nil {
		fmt.Fprintln(os.Stderr, "record workflow reference:", err)
	}
}

func (s *Server) writeWorkflowStepReference(ctx context.Context, id, step string, reference object) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	title, url, err := saveWorkflowReference(ctx, tx, id, &step, reference)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE workflow_runs SET subject_json=json_set(subject_json,
 '$.title',coalesce(nullif(?,''),json_extract(subject_json,'$.title')),
 '$.url',coalesce(subject_url,?)),subject_url=coalesce(subject_url,?)
 WHERE run_id=? AND subject_kind=? AND subject_key=?`, utf16Prefix(title, 200), url, url, id, reference["kind"], reference["key"])
	if err != nil {
		return err
	}
	if err = tx.Commit(); err == nil {
		s.workflows.runUpdated()
	}
	return err
}
