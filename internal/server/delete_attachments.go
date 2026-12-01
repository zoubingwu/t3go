package server

import (
	"context"
	"database/sql"
	"math"
	"slices"
	"strings"
)

// A run fork reads its source through the fork point, including through nested forks.
const lastShownRuns = `WITH RECURSIVE showing(thread_id, deleted_at, through) AS (
  SELECT fork.thread_id, fork.deleted_at, fork_run.ordinal
  FROM orchestration_v2_projection_context_transfers AS transfer
  JOIN orchestration_v2_projection_threads AS fork
    ON fork.thread_id = transfer.target_thread_id
  JOIN orchestration_v2_projection_runs AS fork_run
    ON fork_run.run_id = json_extract(fork.payload_json, '$.forkedFrom.runId')
  WHERE transfer.source_thread_id = ?1
    AND transfer.type = 'fork'
    AND fork_run.thread_id = ?1
    AND json_extract(fork.payload_json, '$.forkedFrom.type') = 'run'
    AND json_extract(fork.payload_json, '$.forkedFrom.threadId') = ?1
    AND json_extract(fork.payload_json, '$.lineage.sideChat') IS NOT 1
  UNION
  SELECT child.thread_id, child.deleted_at, showing.through
  FROM showing
  JOIN orchestration_v2_projection_context_transfers AS transfer
    ON transfer.source_thread_id = showing.thread_id AND transfer.type = 'fork'
  JOIN orchestration_v2_projection_threads AS child
    ON child.thread_id = transfer.target_thread_id
  WHERE json_extract(child.payload_json, '$.forkedFrom.type') = 'run'
    AND json_extract(child.payload_json, '$.forkedFrom.threadId') = showing.thread_id
    AND json_extract(child.payload_json, '$.lineage.sideChat') IS NOT 1
)
SELECT
  MAX(through) AS with_fork,
  MAX(CASE WHEN thread_id <> ?2 THEN through END) AS without_fork
FROM showing
WHERE deleted_at IS NULL`

const deletedForkSources = `WITH RECURSIVE source(thread_id) AS (
    SELECT json_extract(thread.payload_json, '$.forkedFrom.threadId')
    FROM orchestration_v2_projection_threads AS thread
    WHERE thread.thread_id = ?1
      AND json_extract(thread.payload_json, '$.forkedFrom.type') = 'run'
      AND json_extract(thread.payload_json, '$.lineage.sideChat') IS NOT 1
    UNION
    SELECT json_extract(thread.payload_json, '$.forkedFrom.threadId')
    FROM orchestration_v2_projection_threads AS thread
    JOIN source USING (thread_id)
    WHERE thread.deleted_at IS NOT NULL
      AND json_extract(thread.payload_json, '$.forkedFrom.type') = 'run'
      AND json_extract(thread.payload_json, '$.lineage.sideChat') IS NOT 1
  )
  SELECT thread.thread_id
  FROM source
  JOIN orchestration_v2_projection_threads AS thread USING (thread_id)
  WHERE thread.deleted_at IS NOT NULL`

const pendingGuestFiles = `SELECT DISTINCT json_extract(a.value,'$.id') FROM orchestration_v2_projection_threads t,json_each(t.payload_json,'$.guestShare.messages') m,
 json_each(m.value,'$.attachments') a WHERE t.thread_id=?1 AND json_extract(m.value,'$.status')='pending' AND json_type(a.value,'$.id')='text'`

func filesInRuns(ctx context.Context, tx *sql.Tx, thread string, from, through int64) ([]string, error) {
	between := ` AND coalesce((SELECT ordinal FROM orchestration_v2_projection_runs WHERE run_id=r.run_id),-1) BETWEEN ?2 AND ?3`
	args := []any{thread, from, through}
	if from == -1 && through == math.MaxInt64 {
		between = ""
		args = args[:1]
	}
	var files []string
	for _, query := range []string{
		`SELECT DISTINCT json_extract(a.value,'$.id') FROM orchestration_v2_projection_messages r,json_each(r.payload_json,'$.attachments') a WHERE r.thread_id=?1 AND json_type(a.value,'$.id')='text'`,
		`SELECT DISTINCT json_extract(a.value,'$.id') FROM orchestration_v2_projection_turn_items r,json_each(r.payload_json,'$.questionAnswer.attachmentsByQuestionId') q,json_each(q.value) a WHERE r.thread_id=?1 AND r.type='user_input_request' AND json_type(a.value,'$.id')='text'`,
	} {
		ids, err := queryIDs(ctx, tx, query+between, args...)
		if err != nil {
			return nil, err
		}
		files = append(files, ids...)
	}
	renders, err := objects(tx, `SELECT payload_json FROM orchestration_v2_projection_turn_items r WHERE r.thread_id=?1 AND r.type='dynamic_tool' AND (payload_json LIKE '%htmlRender%' OR payload_json LIKE '%t3McpApp%' OR payload_json LIKE '%preview_recording_stop%')`+between, args...)
	if err != nil {
		return nil, err
	}
	for _, item := range renders {
		id := renderAttachment(item)
		if parts := attachmentID.FindStringSubmatch(id); parts != nil && strings.ToLower(parts[1]) == attachmentSegment(thread) {
			files = append(files, id)
		}
	}
	return files, nil
}

func deletionAttachmentIDs(ctx context.Context, tx *sql.Tx, thread string) ([]string, error) {
	sources, err := queryIDs(ctx, tx, deletedForkSources, thread)
	if err != nil {
		return nil, err
	}
	var result []string
	for _, source := range append([]string{thread}, sources...) {
		var with, without sql.NullInt64
		if err = tx.QueryRowContext(ctx, lastShownRuns, source, thread).Scan(&with, &without); err != nil {
			return nil, err
		}
		from, through := int64(-1), int64(math.MaxInt64)
		if source == thread {
			if with.Valid {
				from = with.Int64 + 1
			}
		} else {
			if !with.Valid {
				continue
			}
			through = with.Int64
			if without.Valid {
				from = without.Int64 + 1
			}
		}
		ids, err := filesInRuns(ctx, tx, source, from, through)
		if err != nil {
			return nil, err
		}
		// The same attachment may appear on both sides of the last visible run.
		if from >= 0 && len(ids) > 0 {
			saved, err := filesInRuns(ctx, tx, source, -1, from-1)
			if err != nil {
				return nil, err
			}
			keep := map[string]bool{}
			for _, id := range saved {
				keep[id] = true
			}
			ids = slices.DeleteFunc(ids, func(id string) bool { return keep[id] })
		}
		result = append(result, ids...)
		if source == thread {
			guest, err := queryIDs(ctx, tx, pendingGuestFiles, thread)
			if err != nil {
				return nil, err
			}
			result = append(result, guest...)
		}
	}
	seen := map[string]bool{}
	return slices.DeleteFunc(result, func(id string) bool {
		if seen[id] {
			return true
		}
		seen[id] = true
		return false
	}), nil
}
