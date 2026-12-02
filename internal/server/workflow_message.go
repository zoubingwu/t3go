package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"
)

//go:embed workflow_journal.sql
var workflowJournalSchema string

func (s *Server) ensureWorkflowJournal(ctx context.Context) error {
	if s.workflows.journalReady.Load() {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, workflowJournalSchema); err != nil {
		return err
	}
	if err = tx.Commit(); err == nil {
		s.workflows.journalReady.Store(true)
	}
	return err
}

type workflowMessage struct {
	run, engine, tag, key string
}

func (m workflowMessage) messageID() string {
	key := "Workflow/" + m.engine + "/" + m.run + "/" + m.tag + "/" + m.key
	if jsLength(key) <= 255 {
		return key
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// Execution IDs are hexadecimal. The release routes their messages to one of 300 shards.
func workflowShard(id string) string {
	h := uint32(5381)
	for i := len(id) - 1; i >= 0; i-- {
		h = h*33 ^ uint32(id[i])
	}
	shard := int32(h&0xbfffffff|(h>>1)&0x40000000) % 300
	if shard < 0 {
		shard = -shard
	}
	return "default:" + strconv.Itoa(int(shard)+1)
}

func workflowMessageID(ctx context.Context, tx *sql.Tx) (int64, error) {
	// Message and reply IDs share the release's millisecond clock, epoch and 22 low bits.
	floor := (time.Now().UnixMilli() - 1735689600000) << 22
	var id int64
	err := tx.QueryRowContext(ctx, `SELECT max(?,coalesce((SELECT max(id) FROM cluster_messages),0)+1,
		coalesce((SELECT max(id) FROM cluster_replies),0)+1)`, floor).Scan(&id)
	return id, err
}

func (m workflowMessage) request(ctx context.Context, tx *sql.Tx, payload string) (int64, error) {
	var id int64
	key := m.messageID()
	err := tx.QueryRowContext(ctx, "SELECT id FROM cluster_messages WHERE message_id=?", key).Scan(&id)
	if err == nil || !errors.Is(err, sql.ErrNoRows) {
		return id, err
	}
	id, err = workflowMessageID(ctx, tx)
	if err != nil {
		return 0, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO cluster_messages(id,request_id,message_id,shard_id,entity_type,entity_id,kind,tag,payload,headers)
	VALUES(?,?,?,?,?,?,0,?,?,'{}')`, id, id, key, workflowShard(m.run), "Workflow/"+m.engine, m.run, m.tag, payload)
	return id, err
}

func finishWorkflowMessage(ctx context.Context, tx *sql.Tx, request int64, reply any) error {
	id, err := workflowMessageID(ctx, tx)
	if err != nil {
		return err
	}
	err = tx.QueryRowContext(ctx, `INSERT INTO cluster_replies(id,kind,request_id,payload) VALUES(?,0,?,?)
	ON CONFLICT(request_id,kind) DO UPDATE SET payload=excluded.payload RETURNING id`, id, request, jsonValue(object{"_tag": "Success", "value": reply})).Scan(&id)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE cluster_messages SET last_reply_id=?,processed=1 WHERE id=?", id, request)
	return err
}

func workflowComplete(value any) object {
	return object{"_tag": "Complete", "exit": object{"_tag": "Success", "value": value}}
}

func (m workflowMessage) saved(ctx context.Context, tx *sql.Tx) (any, error) {
	var payload []byte
	err := tx.QueryRowContext(ctx, `SELECT r.payload FROM cluster_messages m JOIN cluster_replies r ON r.id=m.last_reply_id
	WHERE m.message_id=?`, m.messageID()).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r struct {
		Tag   string `json:"_tag"`
		Value struct {
			Tag  string `json:"_tag"`
			Exit struct {
				Tag   string          `json:"_tag"`
				Value json.RawMessage `json:"value"`
			} `json:"exit"`
		} `json:"value"`
	}
	if err = json.Unmarshal(payload, &r); err != nil {
		return nil, err
	}
	if r.Tag != "Success" || r.Value.Tag != "Complete" || r.Value.Exit.Tag != "Success" {
		return nil, nil
	}
	return object{"value": r.Value.Exit.Value}, nil
}

func workflowRootMessage(ctx context.Context, tx *sql.Tx, id string) (int64, error) {
	var key, tag, input string
	if err := tx.QueryRowContext(ctx, "SELECT engine_tag,idempotency_key,coalesce(input_json,'null') FROM workflow_runs WHERE run_id=?", id).Scan(&tag, &key, &input); err != nil {
		return 0, err
	}
	return (workflowMessage{id, tag, "run", ""}).request(ctx, tx, jsonValue(object{"idempotencyKey": key, "input": json.RawMessage(input)}))
}

func journalWorkflowOutcome(ctx context.Context, tx *sql.Tx, id, status string, reason *string, value json.RawMessage) error {
	q := "DELETE FROM workflow_pool_places WHERE run_id=?"
	if status == "paused" {
		q = "UPDATE workflow_pool_places SET state='away' WHERE run_id=? AND state='held'"
	}
	if _, err := tx.ExecContext(ctx, q, id); err != nil {
		return err
	}
	req, err := workflowRootMessage(ctx, tx, id)
	if err != nil {
		return err
	}
	if status == "paused" {
		return finishWorkflowMessage(ctx, tx, req, object{"_tag": "Suspended", "failed": true})
	}
	out := object{"outcome": status, "value": value}
	if reason != nil {
		out["reason"] = *reason
	}
	return finishWorkflowMessage(ctx, tx, req, workflowComplete(out))
}

func activityMessage(id, tag, name string, attempt int) workflowMessage {
	return workflowMessage{id, tag, "activity", fmt.Sprintf("%s/%d", name, attempt)}
}

// Reopen the engine request in the same transaction as the visible transition out of pause.
func (s *Server) unpauseWorkflow(ctx context.Context, id string, pauses int, updated string) (bool, error) {
	if err := s.ensureWorkflowJournal(ctx); err != nil {
		return false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	r, err := tx.ExecContext(ctx, `UPDATE workflow_runs SET status='running',detail=NULL,held=0,updated_at=?
	WHERE run_id=? AND status='paused' AND ended_at IS NULL AND (?='' OR (pauses=? AND updated_at=? AND held=0))`, now(), id, updated, pauses, updated)
	if err != nil {
		return false, err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return false, nil
	}
	req, err := workflowRootMessage(ctx, tx, id)
	if err != nil {
		return false, err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM cluster_replies WHERE request_id=? AND kind=0", req); err != nil {
		return false, err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE cluster_messages SET processed=0,last_reply_id=NULL,last_read=NULL WHERE id=?", req); err != nil {
		return false, err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE workflow_pool_places SET state='returning' WHERE run_id=? AND state='away'", id); err != nil {
		return false, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE workflow_runs SET status='waiting',detail='queue '||(SELECT pool FROM workflow_pool_places WHERE run_id=? AND state='returning' ORDER BY seq LIMIT 1)
 WHERE run_id=? AND EXISTS(SELECT 1 FROM workflow_pool_places WHERE run_id=? AND state='returning')`, id, id, id); err != nil {
		return false, err
	}
	return true, s.commitWorkflowPlaces(ctx, tx)
}
