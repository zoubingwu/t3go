package server

import (
	"context"
	"database/sql"
)

// Read activity, blockers and pending work from a single committed snapshot.
func (s *Server) settlementCandidates(ctx context.Context, id string) ([]object, error) {
	tx, err := s.exportReaders.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	filter := ""
	var args []any
	if id != "" {
		filter, args = " AND t.thread_id=?", []any{id}
	}
	rows, err := tx.QueryContext(ctx, `SELECT t.payload_json,r.run_id,r.status,r.requested_at,json_extract(r.payload_json,'$.startedAt'),r.completed_at,
		(SELECT max(m.updated_at) FROM orchestration_v2_projection_messages m WHERE m.thread_id=t.thread_id AND m.role='user' AND NOT `+idleShellMessage+`),
		(SELECT max(m.updated_at) FROM orchestration_v2_projection_messages m WHERE m.thread_id=t.thread_id AND m.role='user' AND NOT `+idleShellMessage+`
		 AND (json_extract(m.payload_json,'$.createdBy')='user' OR (json_extract(m.payload_json,'$.createdBy')='agent' AND json_extract(m.payload_json,'$.creationSource')='mcp')))
		FROM orchestration_v2_projection_threads t LEFT JOIN orchestration_v2_projection_runs r ON r.run_id=(
		 SELECT c.run_id FROM orchestration_v2_projection_runs c WHERE c.thread_id=t.thread_id AND NOT `+silentShellRun("c")+` ORDER BY c.ordinal DESC,c.run_id DESC LIMIT 1)
		WHERE t.deleted_at IS NULL`+filter+`
		AND json_extract(t.payload_json,'$.archivedAt') IS NULL AND json_extract(t.payload_json,'$.settledOverride') IS NULL
		AND json_extract(t.payload_json,'$.pinnedAt') IS NULL AND json_extract(t.payload_json,'$.autoSettleDisabledAt') IS NULL
		AND (json_extract(t.payload_json,'$.lineage.relationshipToParent') IS NOT 'subagent'
		 OR NOT EXISTS (SELECT 1 FROM orchestration_v2_projection_threads p WHERE p.thread_id=json_extract(t.payload_json,'$.lineage.parentThreadId')
		  AND p.deleted_at IS NULL AND json_extract(p.payload_json,'$.archivedAt') IS NULL AND json_extract(p.payload_json,'$.settledOverride') IS NOT 'settled')
		 OR ((r.status IN ('completed','interrupted','failed','cancelled','rolled_back')
		   OR (r.run_id IS NULL AND EXISTS (SELECT 1 FROM orchestration_v2_projection_subagents task WHERE task.child_thread_id=t.thread_id)))
		  AND NOT EXISTS (SELECT 1 FROM orchestration_v2_projection_subagents task WHERE task.child_thread_id=t.thread_id AND
		   (task.status NOT IN ('completed','failed','cancelled','interrupted') OR task.completion_delivery_state IN ('pending','claimed')))))
		AND NOT EXISTS (SELECT 1 FROM orchestration_v2_projection_runs active WHERE active.thread_id=t.thread_id AND active.status IN ('preparing','starting','running','waiting'))
		AND NOT EXISTS (SELECT 1 FROM orchestration_v2_projection_runtime_requests req WHERE req.thread_id=t.thread_id AND req.status='pending')
		AND NOT EXISTS (SELECT 1 FROM orchestration_v2_projection_turn_items link WHERE link.thread_id=t.thread_id AND link.type='link_request' AND link.status='waiting'
		 AND NOT EXISTS (SELECT 1 FROM orchestration_v2_projection_messages m WHERE m.thread_id=t.thread_id AND m.role='user' AND json_extract(m.payload_json,'$.createdBy')='user'
		  AND NOT `+idleShellMessage+` AND m.updated_at>coalesce(json_extract(link.payload_json,'$.startedAt'),link.updated_at)))
		ORDER BY t.updated_at,t.thread_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var threads []object
	for rows.Next() {
		var raw []byte
		var run, status, requested, started, ended, prompt, resumed sql.NullString
		if err := rows.Scan(&raw, &run, &status, &requested, &started, &ended, &prompt, &resumed); err != nil {
			return nil, err
		}
		t, _ := decodeStoredJSON("OrchestrationV2AppThreadJson", raw).(object)
		if t == nil {
			return nil, &projectionSchemaError{"OrchestrationV2AppThreadJson", raw}
		}
		if run.Valid {
			t["latestRunId"] = run.String
		}
		t["status"] = status.String
		t["latestRunRequestedAt"] = requested.String
		t["latestRunStartedAt"] = started.String
		t["latestRunCompletedAt"] = ended.String
		t["latestUserMessageAt"] = prompt.String
		t["latestResumingMessageAt"] = resumed.String
		threads = append(threads, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(threads) == 0 {
		return nil, nil
	}
	work, err := loadShellWork(tx, threads)
	if err != nil {
		return nil, err
	}
	for _, t := range threads {
		t["pendingBackgroundTasks"] = work[rawString(t, "id")].pending(t)
	}
	return threads, nil
}
