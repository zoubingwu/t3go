package server

import (
	"database/sql"
	"encoding/json"
	"errors"
)

// A queued message stays hidden until its run starts delivering input.
const heldShellInput = `(SELECT count(*) FROM orchestration_v2_projection_turn_items held
 INDEXED BY orchestration_v2_projection_turn_items_queued_input_idx
 WHERE held.run_id=r.run_id AND held.type='user_message' AND json_valid(held.payload_json)
 AND json_extract(held.payload_json,'$.inputIntent')='queued_turn'
 AND NOT EXISTS (SELECT 1 FROM orchestration_v2_projection_runs started WHERE started.run_id=held.run_id
 AND started.status<>'queued' AND json_extract(started.payload_json,'$.startedAt') IS NOT NULL))`

const shellOwnCount = `totals.item_count - coalesce((SELECT sum(CASE WHEN r.status='rolled_back'
 THEN counts.item_count ELSE ` + heldShellInput + ` END)
 FROM orchestration_v2_projection_runs r INDEXED BY orchestration_v2_projection_runs_hidden_items_idx
 JOIN orchestration_v2_projection_turn_item_counts counts ON counts.thread_id=r.thread_id AND counts.run_key=r.run_id
 WHERE r.thread_id=totals.thread_id AND r.status IN ('rolled_back','queued','cancelled')),0)`

type shellForkSource struct {
	thread     object
	membership sql.NullString
}

func shellFork(t object) object {
	fork := asObject(t["forkedFrom"])
	if fork["type"] == "run" && asObject(t["lineage"])["sideChat"] != true {
		return fork
	}
	return nil
}

func shellCountSource(tx *sql.Tx, id string, cache map[string]*shellForkSource) (*shellForkSource, error) {
	if v, ok := cache[id]; ok {
		return v, nil
	}
	var raw string
	var s shellForkSource
	err := tx.QueryRow("SELECT payload_json,fork_run_ids_json FROM orchestration_v2_projection_threads WHERE thread_id=?", id).Scan(&raw, &s.membership)
	if errors.Is(err, sql.ErrNoRows) {
		cache[id] = nil
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal([]byte(raw), &s.thread); err != nil {
		return nil, err
	}
	cache[id] = &s
	return &s, nil
}

// Each inherited prefix ends at its own fork boundary, even for multi-level forks.
func shellInheritedCount(tx *sql.Tx, thread object, cache map[string]*shellForkSource) (int, error) {
	count := 0
	seen := make(map[string]bool)
	for fork := shellFork(thread); fork != nil; fork = shellFork(thread) {
		id := rawString(thread, "id")
		if seen[id] {
			break
		}
		seen[id] = true
		child, err := shellCountSource(tx, id, cache)
		if err != nil {
			return 0, err
		}
		parent, err := shellCountSource(tx, rawString(fork, "threadId"), cache)
		if err != nil {
			return 0, err
		}
		if parent == nil {
			break
		}
		var n int
		err = tx.QueryRow(`SELECT
 CASE WHEN ?='v1_import' THEN coalesce((SELECT item_count FROM orchestration_v2_projection_turn_item_counts
 WHERE thread_id=boundary.thread_id AND run_key=''),0) ELSE 0 END +
 coalesce((SELECT sum(c.item_count - CASE WHEN r.status IN ('queued','cancelled') OR (r.status='rolled_back'
 AND EXISTS (SELECT 1 FROM orchestration_v2_projection_run_attempts attempts WHERE attempts.run_id=r.run_id AND attempts.status='cancelled'))
 THEN `+heldShellInput+` ELSE 0 END) FROM orchestration_v2_projection_runs r
 JOIN orchestration_v2_projection_turn_item_counts c ON c.thread_id=r.thread_id AND c.run_key=r.run_id
 WHERE r.thread_id=boundary.thread_id AND r.ordinal<=boundary.ordinal AND
 CASE WHEN ? IS NULL THEN r.status<>'rolled_back' OR r.completed_at IS NULL OR julianday(r.completed_at)>=julianday(?)
 ELSE r.run_id IN (SELECT value FROM json_each(?)) END),0)
 FROM orchestration_v2_projection_runs boundary WHERE boundary.thread_id=? AND boundary.run_id=?`,
			parent.thread["historyOrigin"], child.membership, thread["createdAt"], child.membership, parent.thread["id"], fork["runId"]).Scan(&n)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
		count += n + 1
		thread = parent.thread
	}
	return count, nil
}
