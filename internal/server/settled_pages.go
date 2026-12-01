package server

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"strings"
)

const shellSequenceSQL = `SELECT coalesce(max(sequence),0) FROM orchestration_events INDEXED BY idx_orchestration_events_application_high_water
 WHERE aggregate_kind='project' OR (application_event_version=2 AND aggregate_kind='thread')`

func validateSettledPage(p object) error {
	v, ok := p["before"]
	if !ok {
		return errors.New("Missing key\n  at [\"before\"]")
	}
	b, ok := v.(object)
	if !ok {
		return errors.New("Expected object\n  at [\"before\"]")
	}
	for _, key := range []string{"settledAt", "threadId"} {
		if _, ok := b[key]; key == "threadId" && !ok {
			continue
		}
		value, err := inputString(b, key, key == "threadId", key == "threadId", 0)
		if err != nil {
			return errors.New(strings.Replace(err.Error(), "  at [", "  at [\"before\"][", 1))
		}
		b[key] = value
	}
	if err := validatePaletteProjects(p); err != nil {
		return err
	}
	limit, ok := p["limit"]
	if !ok {
		return errors.New("Missing key\n  at [\"limit\"]")
	}
	n, ok := limit.(float64)
	switch {
	case !ok:
		return errors.New("Expected number\n  at [\"limit\"]")
	case math.Trunc(n) != n:
		return errors.New("Expected an integer\n  at [\"limit\"]")
	case n < 0 || n > 50:
		return errors.New("Expected a value between 0 and 50\n  at [\"limit\"]")
	}
	return nil
}

func readSettledShells(ctx context.Context, tx *sql.Tx, ids []string) (object, error) {
	threads := make([]object, 0, len(ids))
	if len(ids) > 0 {
		rows, err := shellThreadRows(tx, "t.archived_at IS NULL AND t.thread_id IN (SELECT value FROM json_each(?))", jsonValue(ids))
		if err != nil {
			return nil, err
		}
		byID := make(map[string]object, len(rows))
		for _, t := range rows {
			byID[rawString(t, "id")] = t
		}
		for _, id := range ids {
			if t := byID[id]; t != nil {
				threads = append(threads, t)
			}
		}
	}
	var seq int64
	if err := tx.QueryRowContext(ctx, shellSequenceSQL).Scan(&seq); err != nil {
		return nil, err
	}
	return object{"threads": threads, "snapshotSequence": seq}, nil
}

func listSettledPage(ctx context.Context, tx *sql.Tx, p object) ([]string, []object, error) {
	before := asObject(p["before"])
	const at = `json_extract(t.payload_json,'$.settledAt')`
	filter := paletteVisibleThread + ` AND json_extract(t.payload_json,'$.settledOverride')='settled' AND (` + at + ` < ?`
	args := []any{before["settledAt"]}
	if id, ok := before["threadId"]; ok {
		filter += " OR (" + at + "=? AND t.thread_id>?)"
		args = append(args, before["settledAt"], id)
	}
	filter += ")"
	if projects, ok := p["projectIds"]; ok {
		filter += " AND t.project_id IN (SELECT value FROM json_each(?))"
		args = append(args, jsonValue(projects))
	}
	var ids []string
	counts := []object{}
	limit := int(p["limit"].(float64))
	query := "SELECT t.project_id,count(*) FROM orchestration_v2_projection_threads t WHERE " + filter + " GROUP BY t.project_id"
	if limit > 0 {
		query = "SELECT t.thread_id FROM orchestration_v2_projection_threads t WHERE " + filter + " ORDER BY " + at + " DESC,t.thread_id LIMIT ?"
		args = append(args, limit)
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if limit == 0 {
			var n int
			if err := rows.Scan(&id, &n); err != nil {
				return nil, nil, err
			}
			counts = append(counts, object{"projectId": id, "count": n})
		} else {
			if err := rows.Scan(&id); err != nil {
				return nil, nil, err
			}
			ids = append(ids, id)
		}
	}
	return ids, counts, rows.Err()
}

func (s *Server) olderSettledPage(ctx context.Context, p object) (object, error) {
	const message = "Failed to load older settled threads"
	tx, err := s.exportReaders.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, shellReadFailure(message, err)
	}
	defer tx.Rollback()
	ids, counts, err := listSettledPage(ctx, tx, p)
	if err != nil {
		return nil, shellReadFailure(message, err)
	}
	page, err := readSettledShells(ctx, tx, ids)
	if err != nil {
		return nil, shellReadFailure(message, err)
	}
	page["counts"] = counts
	return page, tx.Commit()
}

func shellReadFailure(message string, err error) error {
	cause := sqliteFailure(err)
	var schema *projectionSchemaError
	if errors.As(err, &schema) {
		cause = namedCause("SchemaError", schema.detail(), nil)
	}
	read := namedCause("ProjectionStoreReadError", "Failed to read orchestration projection for thread thread:shell.", cause)
	return &rpcFailure{object{"_tag": "OrchestrationV2GetShellSnapshotError", "message": message, "cause": namedCause("OrchestratorProjectionError", "Failed to load orchestration projection for thread thread:shell.", read)}}
}
