package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"

	"github.com/google/uuid"
)

const legacyRows = `SELECT thread.thread_id,thread.project_id,thread.title,thread.model_selection_json,thread.runtime_mode,
 thread.interaction_mode,thread.branch,thread.worktree_path,thread.created_at,thread.updated_at,thread.archived_at,
 thread.settled_override,thread.settled_at,thread.unsettled_at,thread.snoozed_until,thread.snoozed_at,
 thread.pinned_at,thread.auto_settle_disabled_at,thread.pin_order_key,thread.linked_pull_request_json,
 thread.branch_pull_request_json,thread.active_order_key,thread.deleted_at,
 (SELECT json_group_array(json_object('host',host,'repository',repository,'number',number,'url',url,
 'source',source,'linkedAt',linked_at,'snapshot',json(snapshot_json),'stack',json(stack_json)))
 FROM projection_thread_pull_requests WHERE thread_id=thread.thread_id) AS pull_requests_json`

// Fetch named SQLite columns without leaving a cursor open while the same store writes.
func legacyRowsFrom(q queryer, query string, args ...any) ([]object, error) {
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	values := make([]any, len(names))
	dest := make([]any, len(names))
	for i := range dest {
		dest[i] = &values[i]
	}
	var all []object
	for rows.Next() {
		if err = rows.Scan(dest...); err != nil {
			return nil, err
		}
		row := object{}
		for i, k := range names {
			row[k] = values[i]
		}
		all = append(all, row)
	}
	return all, rows.Err()
}

const legacyMessages = `SELECT message_id,thread_id,role,text,attachments_json,context_json,is_streaming,created_at,updated_at,
 ROW_NUMBER() OVER (ORDER BY created_at,message_id) AS ordinal FROM projection_thread_messages
 WHERE thread_id=? AND role IN ('user','assistant')`

// Read only the two preview bodies at startup. The counts use the historical message index.
const legacyPreviewMessages = `WITH selected(id) AS (
 SELECT (SELECT message_id FROM projection_thread_messages WHERE thread_id=?1 AND role='user'
   ORDER BY created_at DESC,message_id DESC LIMIT 1)
 UNION SELECT (SELECT message_id FROM projection_thread_messages WHERE thread_id=?1 AND role IN ('user','assistant')
   ORDER BY created_at DESC,message_id DESC LIMIT 1)
 )
 SELECT m.message_id,m.thread_id,m.role,m.text,m.attachments_json,m.context_json,m.is_streaming,m.created_at,m.updated_at,
 (SELECT COUNT(*) FROM projection_thread_messages earlier WHERE earlier.thread_id=?1 AND earlier.role IN ('user','assistant')
  AND (earlier.created_at,earlier.message_id)<=(m.created_at,m.message_id)) AS ordinal
 FROM selected JOIN projection_thread_messages m ON m.message_id=selected.id ORDER BY ordinal`

var repairFields = []string{"pinnedAt", "pinOrderKey", "snoozedUntil", "snoozedAt", "unsettledAt", "linkedPullRequest", "pullRequests", "branchPullRequest", "activeOrderKey"}

func (s *Server) reconcileLegacyThreads() error {
	at := now()
	var absent []string
	for _, key := range repairFields {
		absent = append(absent, "json_type(p.payload_json,'$."+key+"') IS NULL")
	}
	repairs, err := legacyRowsFrom(s.db, legacyRows+`, p.payload_json FROM projection_threads thread
 JOIN orchestration_v2_legacy_imports i USING(thread_id)
 JOIN orchestration_v2_projection_threads p USING(thread_id) WHERE `+strings.Join(absent, " OR ")+` ORDER BY thread.created_at,thread.thread_id`)
	if err != nil {
		return err
	}
	for _, r := range repairs {
		current, _ := legacyDecode("OrchestrationV2AppThreadJson", rawString(r, "payload_json")).(object)
		if current == nil {
			continue
		}
		old := legacyThread(r, at)
		if _, ok := current["pullRequests"]; !ok {
			links := old["pullRequests"].([]any)
			if single, exists := current["linkedPullRequest"]; exists {
				if single == nil {
					links = []any{}
				} else if len(links) == 0 {
					links = addLegacyLink(nil, single)
				}
			}
			current["pullRequests"] = links
		}
		for _, k := range append(slices.Clone(repairFields), "autoSettleDisabledAt") {
			if _, exists := current[k]; !exists {
				current[k] = old[k]
			}
		}
		if err := s.legacyTransaction(func(tx *sql.Tx) error { return writeLegacyThread(tx, current, "metadata-repair:"+uuid.NewString(), at) }); err != nil {
			return err
		}
	}
	rows, err := legacyRowsFrom(s.db, legacyRows+` FROM projection_threads thread WHERE NOT EXISTS (
 SELECT 1 FROM orchestration_events AS event INDEXED BY orchestration_events_v2_created_threads_idx
 WHERE event.application_event_version=2 AND event.aggregate_kind='thread'
 AND event.stream_id=thread.thread_id AND event.event_type='thread.created')
 ORDER BY thread.created_at,thread.thread_id`)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if err := s.legacyTransaction(func(tx *sql.Tx) error {
			t := legacyThread(r, at)
			if err := writeLegacyThread(tx, t, "created", rawString(t, "createdAt")); err != nil {
				return err
			}
			previews, err := legacyRowsFrom(tx, legacyPreviewMessages, t["id"])
			if err != nil {
				return err
			}
			for _, m := range previews {
				if err := saveLegacyPosition(s.ctx, tx, m); err != nil {
					return err
				}
				if err := writeLegacyMessage(tx, m, at); err != nil {
					return err
				}
			}
			if err := writeLegacyThread(tx, t, "shell", rawString(t, "updatedAt")); err != nil {
				return err
			}
			_, err = tx.Exec(`INSERT INTO orchestration_v2_legacy_imports(thread_id,source_updated_at,shell_imported_at,imported_message_count)
   VALUES(?,?,?,?) ON CONFLICT(thread_id) DO NOTHING`, t["id"], r["updated_at"], at, len(previews))
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) legacyTransaction(fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(s.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func writeLegacyThread(tx *sql.Tx, t object, suffix, at string) error {
	if err := saveThreadProjection(tx, t); err != nil {
		return err
	}
	kind := "thread.metadata-updated"
	if suffix == "created" {
		kind = "thread.created"
	}
	id := rawString(t, "id")
	_, err := appendThreadEvent(tx, "migration:v1:thread:"+id+":"+suffix, id, "", kind, at, t, object{"providerInstanceId": t["providerInstanceId"]})
	return err
}

type legacyPositionWriter interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func saveLegacyPosition(ctx context.Context, writer legacyPositionWriter, m object) error {
	_, err := writer.ExecContext(ctx, `INSERT INTO orchestration_v2_turn_item_positions(thread_id,turn_item_id,ordinal) VALUES(?,?,?)
 ON CONFLICT(thread_id,turn_item_id) DO NOTHING`, m["thread_id"], "migration:v1:turn-item:"+rawString(m, "message_id"), m["ordinal"])
	return err
}

type legacyEventBatchError struct {
	count int
	error
}

func (e legacyEventBatchError) Unwrap() error { return e.error }
func legacyTranscriptCause(id string, err error) object {
	cause := sqliteFailure(err)
	var batch legacyEventBatchError
	if errors.As(err, &batch) {
		var projection *projectionWriteError
		if errors.As(batch.error, &projection) {
			cause = namedCause("ProjectionStoreApplyEventError", "Failed to apply orchestration projection event "+projection.event+".", cause)
		} else {
			cause = namedCause("EventStoreAppendEventsError", fmt.Sprintf("Failed to append %d agent orchestration event(s).", batch.count), persistenceSQLCause("OrchestrationEventStore.appendAgentEvents:insert", batch.error))
		}
		cause = namedCause("EventSinkWriteError", fmt.Sprintf("Failed to write %d orchestration V2 event(s).", batch.count), cause)
	}
	return namedCause("LegacyV1ThreadImportError", "Failed to hydrate transcript for legacy v1 thread "+id+".", cause)
}
func (s *Server) ensureLegacyTranscript(id string) error {
	h := fnv.New32a()
	h.Write([]byte(id))
	lock := &s.legacyLocks[h.Sum32()%uint32(len(s.legacyLocks))]
	lock.Lock()
	defer lock.Unlock()
	var pending bool
	err := s.db.QueryRowContext(s.ctx, `SELECT EXISTS(SELECT 1 FROM orchestration_v2_legacy_imports WHERE thread_id=? AND transcript_imported_at IS NULL)`, id).Scan(&pending)
	if err != nil || !pending {
		return err
	}
	at := now()
	rows, err := legacyRowsFrom(s.db, `WITH messages AS (`+legacyMessages+`) SELECT messages.*,
 EXISTS(SELECT 1 FROM orchestration_events WHERE event_id='migration:v1:message:'||messages.message_id
 AND application_event_version=2 AND aggregate_kind='thread' AND stream_id=messages.thread_id) AS imported
 FROM messages ORDER BY ordinal`, id)
	if err != nil {
		return err
	}
	count := len(rows)
	missing := slices.DeleteFunc(rows, func(m object) bool { return m["imported"] == int64(1) })
	for batch := range slices.Chunk(missing, 50) {
		// Each position is independently durable even if a later position or the event batch fails.
		for _, m := range batch {
			if err := saveLegacyPosition(s.ctx, s.db, m); err != nil {
				return err
			}
		}
		if err := s.legacyTransaction(func(tx *sql.Tx) error {
			for _, m := range batch {
				if err := writeLegacyMessage(tx, m, at); err != nil {
					return legacyEventBatchError{2 * len(batch), err}
				}
			}
			return nil
		}); err != nil {
			return err
		}
		s.notify("shell")
		s.notify("thread/" + id)
	}
	_, err = s.db.ExecContext(s.ctx, `UPDATE orchestration_v2_legacy_imports SET transcript_imported_at=?,imported_message_count=?,last_error=NULL WHERE thread_id=?`, now(), count, id)
	return err
}

func (s *Server) importLegacyTranscripts() {
	rows, err := legacyRowsFrom(s.db, `SELECT thread_id FROM orchestration_v2_legacy_imports WHERE transcript_imported_at IS NULL ORDER BY shell_imported_at,thread_id`)
	if err != nil {
		return
	}
	for _, r := range rows {
		if s.ctx.Err() != nil {
			return
		}
		if err := s.ensureLegacyTranscript(rawString(r, "thread_id")); err != nil && s.ctx.Err() == nil {
			s.db.ExecContext(s.ctx, `UPDATE orchestration_v2_legacy_imports SET last_error='Transcript hydration failed; retry on next open.' WHERE thread_id=? AND transcript_imported_at IS NULL`, r["thread_id"])
		}
	}
}
