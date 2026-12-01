package server

import (
	"context"
	"database/sql"
)

func (s *Server) lookupShellRows(ctx context.Context, input object, family bool) (result object, err error) {
	message := "Failed to load the worktree's threads"
	if family {
		message = "Failed to load the thread family"
	}
	defer func() {
		if err != nil {
			err = shellReadFailure(message, err)
		}
	}()
	tx, err := s.exportReaders.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if family {
		threads, err := shellThreadRows(tx, `t.archived_at IS NULL AND CASE WHEN json_valid(t.payload_json) THEN json_extract(t.payload_json,'$.lineage.rootThreadId') END =
 (SELECT json_extract(member.payload_json,'$.lineage.rootThreadId') FROM orchestration_v2_projection_threads member WHERE member.thread_id=?)`, input["threadId"])
		if err != nil {
			return nil, err
		}
		var seq int64
		if err = tx.QueryRowContext(ctx, shellSequenceSQL).Scan(&seq); err != nil {
			return nil, err
		}
		return object{"threads": threads, "snapshotSequence": seq}, tx.Commit()
	}
	path := rawString(input, "worktreePath")
	rows, err := tx.QueryContext(ctx, `SELECT thread_id,json_extract(payload_json,'$.worktreePath') FROM orchestration_v2_projection_threads
 WHERE deleted_at IS NULL AND archived_at IS NULL AND CASE WHEN json_valid(payload_json)
 THEN lower(rtrim(replace(trim(json_extract(payload_json,'$.worktreePath')),'\','/'),'/')) END=lower(rtrim(replace(trim(?),'\','/'),'/')) ORDER BY updated_at,thread_id`, path)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	key := folderCompareKey(path)
	ids := []string{}
	for rows.Next() {
		var id, storedPath string
		if err = rows.Scan(&id, &storedPath); err != nil {
			return nil, err
		}
		if folderCompareKey(storedPath) == key {
			ids = append(ids, id)
		}
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return object{"threadIds": ids}, tx.Commit()
}
