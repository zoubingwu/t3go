package server

import (
	"context"
	"database/sql"
	_ "embed"
	"strings"
	"time"
)

//go:embed maintenance/deleted_threads.sql
var deletedThreadsSQL string

//go:embed maintenance/rebuild_search.sql
var rebuildSearchSQL string

var deletedContentTables = []string{
	"orchestration_v2_turn_item_positions", "orchestration_v2_projection_turn_items",
	"orchestration_v2_projection_messages", "orchestration_v2_projection_nodes",
	"orchestration_v2_projection_runs", "orchestration_v2_projection_subagents",
	"orchestration_v2_projection_context_handoffs", "orchestration_v2_projection_runtime_requests",
	"orchestration_v2_projection_plans", "mcp_app_model_context", "projection_thread_messages",
}

func rebuildOfflineSearch(ctx context.Context, c *sql.Conn) error {
	var exists, readable bool
	if err := c.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE name='orchestration_v2_message_search'),
	 EXISTS(SELECT 1 FROM pragma_table_info('orchestration_v2_projection_messages') WHERE name='search_text')`).Scan(&exists, &readable); err != nil || !exists {
		return err
	}
	tx, err := c.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "INSERT INTO orchestration_v2_message_search(orchestration_v2_message_search) VALUES ('delete-all')"); err != nil {
		return err
	}
	query := rebuildSearchSQL
	if !readable {
		query = strings.Replace(query, "COALESCE(m.search_text, json_extract(m.payload_json, '$.text'))", "json_extract(m.payload_json, '$.text')", 1)
	}
	if _, err = tx.ExecContext(ctx, query, jsWhitespace); err != nil {
		return err
	}
	return tx.Commit()
}

type projectionMaintenance struct {
	*sql.Conn
	betweenPages func()
}

func deleteBatches(ctx context.Context, c projectionMaintenance, query string, args ...any) (int64, error) {
	var total int64
	for {
		res, err := c.ExecContext(ctx, query, args...)
		if err != nil {
			return total, err
		}
		n, err := res.RowsAffected()
		total += n
		c.betweenPages()
		if err != nil || n < 50 {
			return total, err
		}
	}
}
func purgeThreadCandidates(ctx context.Context, c projectionMaintenance, at, thread string) error {
	var content []string
	for _, tbl := range deletedContentTables {
		content = append(content, "OR EXISTS(SELECT 1 FROM "+tbl+" WHERE thread_id=thread.thread_id)")
	}
	query := strings.Replace(deletedThreadsSQL, "{{content}}", strings.Join(content, " "), 1)
	var args []any
	if thread != "" {
		query += ` AND thread.thread_id IN (WITH RECURSIVE candidate(id) AS (
   SELECT ? UNION SELECT json_extract(f.payload_json,'$.forkedFrom.threadId') FROM candidate JOIN orchestration_v2_projection_threads f ON f.thread_id=candidate.id WHERE json_extract(f.payload_json,'$.forkedFrom.type')='run'
  ) SELECT id FROM candidate)`
		args = []any{thread}
	}
	ids, err := queryIDs(ctx, c, query, args...)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := purgeDeletedThread(ctx, c, id, at); err != nil {
			return err
		}
	}
	return nil
}

const threadEventsWhere = "application_event_version=2 AND aggregate_kind='thread' AND stream_id=?1"
const discardThreadEvent = "event_type NOT IN ('thread.created','thread.deleted') AND NOT (event_type='run.updated' AND json_extract(payload_json,'$.status')='running')"
const tombstonePayload = "json_remove(json_set(payload_json,'$.title','Deleted thread'),'$.guestShare')"

func purgeDeletedThread(ctx context.Context, c projectionMaintenance, id, at string) error {
	tomb := "(SELECT " + tombstonePayload + " FROM orchestration_v2_projection_threads WHERE thread_id=?1)"
	head := "(SELECT MAX(sequence) FROM orchestration_events WHERE " + threadEventsWhere + ")"
	if _, err := c.ExecContext(ctx, "UPDATE orchestration_events SET payload_json="+tombstonePayload+" WHERE "+threadEventsWhere+" AND event_type IN ('thread.created','thread.deleted')", id); err != nil {
		return err
	}
	if _, err := c.ExecContext(ctx, "UPDATE orchestration_events SET event_type='thread.deleted', payload_json="+tomb+", metadata_json='{}' WHERE sequence="+head+" AND "+discardThreadEvent, id); err != nil {
		return err
	}
	for _, tbl := range deletedContentTables {
		if _, err := deleteBatches(ctx, c, "DELETE FROM "+tbl+" WHERE rowid IN (SELECT rowid FROM "+tbl+" WHERE thread_id=? LIMIT 50)", id); err != nil {
			return err
		}
	}
	if _, err := deleteBatches(ctx, c, "DELETE FROM orchestration_events WHERE sequence IN (SELECT sequence FROM orchestration_events WHERE "+threadEventsWhere+" AND "+discardThreadEvent+" AND sequence<"+head+" ORDER BY sequence DESC LIMIT 50)", id); err != nil {
		return err
	}
	for _, q := range []string{
		"DELETE FROM orchestration_v2_effect_outbox WHERE thread_id=?1 AND status IN ('succeeded','cancelled')",
		`UPDATE orchestration_v2_effect_outbox SET last_error=NULL,payload_json=CASE WHEN json_type(payload_json,'$.title')='text'
		 THEN json_set(payload_json,'$.title','Deleted thread') ELSE json_remove(payload_json,'$.feedback','$.answers') END WHERE thread_id=?1 AND status='failed'`,
	} {
		if _, err := c.ExecContext(ctx, q, id); err != nil {
			return err
		}
	}
	if _, err := c.ExecContext(ctx, "UPDATE orchestration_v2_legacy_imports SET transcript_imported_at=? WHERE thread_id=? AND transcript_imported_at IS NULL", at, id); err != nil {
		return err
	}
	for _, q := range []string{"UPDATE projection_threads SET title='Deleted thread' WHERE thread_id=?1", "UPDATE orchestration_v2_projection_threads SET title='Deleted thread',payload_json=" + tomb + " WHERE thread_id=?1"} {
		if _, err := c.ExecContext(ctx, q, id); err != nil {
			return err
		}
	}
	return nil
}
func pruneProjectionEvents(ctx context.Context, c projectionMaintenance, when time.Time) (int64, error) {
	const markName = "event-log-prune-mark"
	const throughName = "event-log-pruned-through"
	var projected, mark, through, head, receipts int64
	var markedAt sql.NullString
	err := c.QueryRowContext(ctx, `SELECT coalesce(max(CASE projection_name WHEN 'thread-projections' THEN last_sequence END),0),
	coalesce(max(CASE projection_name WHEN 'event-log-prune-mark' THEN last_sequence END),0),
	max(CASE projection_name WHEN 'event-log-prune-mark' THEN updated_at END),
	coalesce(max(CASE projection_name WHEN 'event-log-pruned-through' THEN last_sequence END),0)
	FROM orchestration_v2_projection_metadata WHERE projection_name IN ('thread-projections','event-log-prune-mark','event-log-pruned-through')`).Scan(&projected, &mark, &markedAt, &through)
	if err != nil {
		return 0, err
	}
	if err = c.QueryRowContext(ctx, "SELECT coalesce((SELECT max(sequence) FROM orchestration_events),0),coalesce((SELECT max(rowid) FROM orchestration_command_receipts),0)").Scan(&head, &receipts); err != nil {
		return 0, err
	}
	at := iso(when)
	writeMark := func(name string, n int64) error {
		_, e := c.ExecContext(ctx, `INSERT INTO orchestration_v2_projection_metadata(projection_name,schema_version,last_sequence,updated_at) VALUES (?,2,?,?)
		ON CONFLICT(projection_name) DO UPDATE SET last_sequence=excluded.last_sequence,updated_at=excluded.updated_at`, name, n, at)
		return e
	}
	t, err := time.Parse(time.RFC3339Nano, markedAt.String)
	due := err == nil && when.Sub(t) >= 24*time.Hour
	var deleted int64
	if due {
		bound := max(through, min(mark, projected))
		if bound > through {
			if err := writeMark(throughName, bound); err != nil {
				return 0, err
			}
		}
		deleted, err = pruneProjectedHistory(ctx, c, bound, head)
		if err != nil {
			return 0, err
		}
	}
	if due || !markedAt.Valid {
		if err := writeMark(markName, head); err != nil {
			return 0, err
		}
	}
	if err := purgeThreadCandidates(ctx, c, at, ""); err != nil {
		return 0, err
	}
	n, err := pruneImportedRows(ctx, c, "orchestration_events", "sequence", "aggregate_kind='thread' AND application_event_version=1", "stream_id", head)
	if err != nil {
		return 0, err
	}
	_, err = pruneImportedRows(ctx, c, "orchestration_command_receipts", "rowid", "aggregate_kind='thread' AND command_type='legacy'", "aggregate_id", receipts)
	return deleted + n, err
}

// Only completed imports can lose their legacy history. Advance a cursor even
// over retained rows so a large unimported prefix is read just once.
func pruneImportedRows(ctx context.Context, c projectionMaintenance, table, key, eligible, stream string, bound int64) (int64, error) {
	var total int64
	next := "SELECT max(n) FROM (SELECT " + key + " AS n FROM " + table + " WHERE " + key + ">? AND " + key + "<=? AND " + eligible + " ORDER BY " + key + " LIMIT 50)"
	remove := "DELETE FROM " + table + " WHERE " + key + ">? AND " + key + "<=? AND " + eligible + " AND " + stream + " IN (SELECT thread_id FROM orchestration_v2_legacy_imports WHERE transcript_imported_at IS NOT NULL)"
	for cursor := int64(0); cursor < bound; {
		var end sql.NullInt64
		if err := c.QueryRowContext(ctx, next, cursor, bound).Scan(&end); err != nil {
			return 0, err
		}
		if !end.Valid {
			break
		}
		result, err := c.ExecContext(ctx, remove, cursor, end.Int64)
		if err != nil {
			return 0, err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return 0, err
		}
		total += count
		c.betweenPages()
		cursor = end.Int64
	}
	return total, nil
}

const promptReference = `event_type IN ('subagent.updated','turn-item.updated')
	AND json_type(payload_json,'$.promptSequence')='integer'`
const streamHead = `SELECT MAX(newer.sequence) FROM orchestration_events AS newer
	WHERE newer.aggregate_kind=event.aggregate_kind AND newer.stream_id=event.stream_id`

func pruneProjectedHistory(ctx context.Context, c projectionMaintenance, bound, head int64) (int64, error) {
	_, err := c.ExecContext(ctx, `CREATE TEMP TABLE prune_refs(seq INTEGER PRIMARY KEY);
	INSERT OR IGNORE INTO prune_refs SELECT json_extract(payload_json,'$.promptSequence') FROM orchestration_events
	WHERE sequence IN (SELECT max(sequence) FROM orchestration_events GROUP BY aggregate_kind,stream_id)
	AND sequence<=? AND `+promptReference, bound)
	if err != nil {
		return 0, err
	}
	storeRefs := `INSERT OR IGNORE INTO prune_refs SELECT json_extract(payload_json,'$.promptSequence') FROM orchestration_events
	WHERE sequence>? AND sequence<=? AND ` + promptReference
	for cursor := bound; cursor < head; {
		next := min(cursor+1000, head)
		if _, err = c.ExecContext(ctx, storeRefs, cursor, next); err != nil {
			return 0, err
		}
		cursor = next
		c.betweenPages()
	}
	var total int64
	for cursor := int64(0); cursor < bound; {
		var end sql.NullInt64
		err := c.QueryRowContext(ctx, "SELECT MAX(sequence) FROM (SELECT sequence FROM orchestration_events WHERE sequence>? AND sequence<=? ORDER BY sequence LIMIT 50)", cursor, bound).Scan(&end)
		if err != nil || !end.Valid {
			return total, err
		}
		// The same write transaction protects any references appended since the last
		// page and removes its obsolete rows. Foreground turns can commit between pages.
		if _, err = c.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
			return total, err
		}
		n, nextHead, err := pruneProjectionPage(ctx, c, storeRefs, head, cursor, end.Int64)
		if err != nil {
			c.ExecContext(context.Background(), "ROLLBACK")
			return total, err
		}
		head = nextHead
		total += n
		cursor = end.Int64
		c.betweenPages()
	}
	return total, nil
}

func pruneProjectionPage(ctx context.Context, c projectionMaintenance, storeRefs string, head, from, to int64) (int64, int64, error) {
	var newHead int64
	err := c.QueryRowContext(ctx, "SELECT COALESCE(MAX(sequence),0) FROM orchestration_events").Scan(&newHead)
	if err == nil && newHead > head {
		_, err = c.ExecContext(ctx, storeRefs, head, newHead)
	}
	if err != nil {
		return 0, head, err
	}
	r, err := c.ExecContext(ctx, `DELETE FROM orchestration_events AS event WHERE sequence>? AND sequence<=? AND application_event_version<>1
	AND event_type<>'thread.created' AND NOT(event_type='run.updated' AND json_extract(payload_json,'$.status') IS 'running')
	AND sequence<>(`+streamHead+`) AND sequence NOT IN (SELECT seq FROM prune_refs)`, from, to)
	if err != nil {
		return 0, head, err
	}
	n, err := r.RowsAffected()
	if err == nil {
		_, err = c.ExecContext(ctx, "COMMIT")
	}
	return n, max(head, newHead), err
}
