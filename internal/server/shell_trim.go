package server

import (
	"database/sql"
	"slices"
	"time"
)

type shellTrim struct{ idle, older bool }
type shellIndexEntry struct {
	id, project                               string
	relation, parent, root, settled, override sql.NullString
	side, pinned, snoozed, mayLive, remote    bool
}

type shellTrimIndex struct {
	rows            []shellIndexEntry
	parents, remote map[string]bool
	before          int64
	counts          []object
}

func readShellTrimIndex(tx *sql.Tx) (*shellTrimIndex, error) {
	rows, err := tx.Query(shellTrimIndexSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	index := &shellTrimIndex{parents: map[string]bool{}, remote: map[string]bool{}, counts: []object{}, before: time.Now().UnixMilli()}
	var settled []int64
	for rows.Next() {
		var r shellIndexEntry
		if err = rows.Scan(&r.id, &r.project, &r.relation, &r.parent, &r.root, &r.side, &r.override, &r.settled, &r.pinned, &r.snoozed, &r.mayLive, &r.remote); err != nil {
			return nil, err
		}
		index.rows = append(index.rows, r)
		if r.remote {
			index.remote[r.id] = true
		}
		if r.relation.String == "subagent" {
			if r.parent.Valid {
				index.parents[r.parent.String] = true
			}
		} else if !r.side && r.override.String == "settled" && r.settled.Valid {
			if at, ok := legacyTime(r.settled.String); ok {
				settled = append(settled, at)
			}
		}
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if len(settled) > 0 {
		slices.Sort(settled)
		index.before = settled[max(0, len(settled)-25)]
	}
	return index, nil
}

func (idx *shellTrimIndex) keptIDs(opts shellTrim) []string {
	ancestors := map[string]bool{}
	for _, r := range idx.rows {
		sub := r.relation.String == "subagent"
		if sub && (!opts.idle || r.mayLive || r.remote || idx.parents[r.id]) || r.side {
			ancestors[r.root.String] = true
			ancestors[r.parent.String] = true
		}
	}
	counts := map[string]int{}
	out := []string{}
	for _, r := range idx.rows {
		if r.relation.String == "subagent" {
			if !opts.idle || r.mayLive || r.remote || idx.parents[r.id] {
				out = append(out, r.id)
			}
			continue
		}
		at, ok := legacyTime(r.settled.String)
		older := opts.older && ok && !r.side && r.override.String == "settled" && at < idx.before
		if older {
			i, found := counts[r.project]
			if !found {
				i = len(idx.counts)
				counts[r.project] = i
				idx.counts = append(idx.counts, object{"projectId": r.project, "count": 0})
			}
			idx.counts[i]["count"] = idx.counts[i]["count"].(int) + 1
		}
		if !older || r.pinned || r.snoozed || r.mayLive || r.remote || ancestors[r.id] {
			out = append(out, r.id)
		}
	}
	return out
}

func liveShell(t object) bool {
	switch t["status"] {
	case "queued", "preparing", "starting", "running", "waiting":
		return true
	}
	tasks, _ := t["pendingBackgroundTasks"].([]object)
	return t["activityRunStatus"] != nil || asObject(t["pendingRuntimeRequest"]) != nil || len(tasks) > 0
}

func (idx *shellTrimIndex) trim(t []object, opts shellTrim) []object {
	if opts.idle {
		t = slices.DeleteFunc(t, func(row object) bool {
			id := rawString(row, "id")
			return asObject(row["lineage"])["relationshipToParent"] == "subagent" && !liveShell(row) && !idx.parents[id] && !idx.remote[id]
		})
	}
	if !opts.older {
		return t
	}
	ancestors := map[string]bool{}
	for _, row := range t {
		lineage := asObject(row["lineage"])
		if lineage["relationshipToParent"] == "subagent" || lineage["sideChat"] == true || lineage["workflowStep"] == true {
			ancestors[rawString(lineage, "rootThreadId")] = true
			ancestors[rawString(lineage, "parentThreadId")] = true
		}
	}
	now := time.Now().UnixMilli()
	return slices.DeleteFunc(t, func(row object) bool {
		lineage := asObject(row["lineage"])
		if row["settledOverride"] != "settled" || lineage["relationshipToParent"] == "subagent" || lineage["sideChat"] == true || lineage["workflowStep"] == true {
			return false
		}
		at, ok := legacyTime(rawString(row, "settledAt"))
		snooze, _ := legacyTime(rawString(row, "snoozedUntil"))
		id := rawString(row, "id")
		return ok && at < idx.before && row["pinnedAt"] == nil && snooze <= now && !liveShell(row) && !ancestors[id] && !idx.remote[id]
	})
}

// Keep the indexed expressions identical to migration 98.
const shellTrimIndexSQL = `SELECT
          t.thread_id,
          t.project_id,
          CASE WHEN json_valid(t.payload_json) THEN json_extract(t.payload_json, '$.lineage.relationshipToParent') END AS relationship_to_parent,
          CASE WHEN json_valid(t.payload_json) THEN json_extract(t.payload_json, '$.lineage.parentThreadId') END AS parent_thread_id,
          CASE WHEN json_valid(t.payload_json) THEN json_extract(t.payload_json, '$.lineage.rootThreadId') END AS root_thread_id,
          CASE WHEN json_valid(t.payload_json) THEN json_extract(t.payload_json, '$.lineage.sideChat') END IS 1 AS side_chat,
          CASE WHEN json_valid(t.payload_json) THEN json_extract(t.payload_json, '$.settledOverride') END AS settled_override,
          CASE WHEN json_valid(t.payload_json) THEN json_extract(t.payload_json, '$.settledAt') END AS settled_at,
          CASE WHEN json_valid(t.payload_json) THEN json_extract(t.payload_json, '$.pinnedAt') END IS NOT NULL AS pinned_at,
          CASE WHEN json_valid(t.payload_json) THEN json_extract(t.payload_json, '$.snoozedUntil') END IS NOT NULL AS snoozed_until,
          (
            t.thread_id IN (
              SELECT r.thread_id FROM orchestration_v2_projection_runs r
              WHERE r.status IN ('queued', 'preparing', 'starting', 'running', 'waiting')
            )
            OR t.thread_id IN (
              SELECT request.thread_id FROM orchestration_v2_projection_runtime_requests request
              WHERE request.status = 'pending'
            )
            OR t.thread_id IN (
              SELECT item.thread_id
              FROM orchestration_v2_projection_turn_items item INDEXED BY orchestration_v2_projection_turn_items_shell_pending_idx
              WHERE item.type IN ('command_execution', 'dynamic_tool', 'subagent')
                AND item.status NOT IN ('completed', 'interrupted', 'failed', 'cancelled')
            )
            OR t.thread_id IN (
              SELECT link_request.thread_id FROM orchestration_v2_projection_turn_items link_request
              WHERE link_request.type = 'link_request' AND link_request.status = 'waiting'
            )
            OR t.thread_id IN (
              SELECT provider_thread.thread_id
              FROM orchestration_v2_projection_provider_threads provider_thread
              WHERE CASE WHEN json_valid(provider_thread.payload_json)
                THEN json_array_length(provider_thread.payload_json, '$.pendingBackgroundTasks') > 0
                ELSE 0 END
            )
            OR CASE WHEN CASE WHEN json_valid(t.payload_json) THEN json_type(t.payload_json, '$.pullRequests[0]') END IS NOT NULL
              THEN EXISTS (
                SELECT 1 FROM json_each(t.payload_json, '$.pullRequests') link
                WHERE json_type(link.value, '$.watch') IS NOT NULL
              )
              ELSE 0 END
          ) AS may_be_live,
          t.thread_id IN (
            SELECT subagent.thread_id FROM orchestration_v2_projection_subagents subagent
            WHERE subagent.origin = 'app_owned'
              AND subagent.child_thread_id IS NULL
              AND json_type(subagent.payload_json, '$.remoteChild') = 'object'
          ) AS has_remote_tasks
        FROM orchestration_v2_projection_threads t
        WHERE t.deleted_at IS NULL
          AND t.archived_at IS NULL
        ORDER BY t.updated_at ASC, t.thread_id ASC`
