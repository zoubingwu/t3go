package server

import (
	"database/sql"
	"os"
	"path/filepath"
)

func restoreOverlap(tx *sql.Tx, owner string, paths []string) (bool, error) {
	rows, err := tx.Query(`SELECT COALESCE(json_extract(t.payload_json,'$.worktreePath'),p.workspace_root) FROM orchestration_v2_projection_threads t LEFT JOIN projection_projects p USING(project_id) WHERE t.thread_id=?1
 UNION SELECT json_extract(payload_json,'$.cwd') FROM orchestration_v2_projection_checkpoint_scopes WHERE thread_id=?1
 UNION SELECT json_extract(s.payload_json,'$.cwd') FROM orchestration_v2_projection_provider_sessions s JOIN orchestration_v2_projection_provider_session_bindings b USING(provider_session_id)
 WHERE b.thread_id=?1 AND s.status!='stopped' AND COALESCE(json_extract(s.payload_json,'$.capabilities.sessions.supportsMultipleProviderThreadsPerSession'),0)=0`, owner)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var path sql.NullString
		if err := rows.Scan(&path); err != nil {
			return false, err
		}
		if !path.Valid {
			return true, nil
		}
		other, err := filepath.EvalSymlinks(path.String)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return false, err
		}
		for _, restored := range paths {
			if inDirectory(other, restored) || inDirectory(restored, other) {
				return true, nil
			}
		}
	}
	return false, rows.Err()
}

func finishedChild(tx *sql.Tx, root string, t object, shells map[string]object) (bool, error) {
	native := t["creationSource"] == "provider"
	if t["status"] != "completed" && !(native && t["status"] == "idle") {
		return false, nil
	}
	if t["activeRunId"] != nil || t["activityRunStatus"] != nil || t["pendingRuntimeRequest"] != nil || len(arrayField(t, "pendingBackgroundTasks")) > 0 {
		return false, nil
	}
	fork := asObject(t["forkedFrom"])
	if fork["type"] != "node" {
		return false, nil
	}
	var ancestors []string
	seen := map[string]bool{}
	for child := t; ; {
		lineage := asObject(child["lineage"])
		parent := rawString(lineage, "parentThreadId")
		if parent == "" || lineage["relationshipToParent"] != "subagent" || seen[parent] {
			return false, nil
		}
		ancestors = append(ancestors, parent)
		if parent == root {
			break
		}
		seen[parent] = true
		child = shells[parent]
	}
	var total, unfinished int
	if err := tx.QueryRow(`SELECT count(*),count(*) FILTER (WHERE status IN ('queued','preparing','starting','running','waiting')) FROM orchestration_v2_projection_runs WHERE thread_id=?`, t["id"]).Scan(&total, &unfinished); err != nil {
		return false, err
	}
	if unfinished > 0 || t["status"] == "idle" && total > 0 {
		return false, nil
	}
	origin := "app_owned"
	if native {
		origin = "provider_native"
	}
	var instance string
	err := tx.QueryRow(`SELECT json_extract(payload_json,'$.providerInstanceId') FROM orchestration_v2_projection_subagents WHERE thread_id=? AND subagent_id=? AND json_extract(payload_json,'$.nodeId')=subagent_id AND json_extract(payload_json,'$.childThreadId')=? AND status='completed' AND json_extract(payload_json,'$.origin')=? LIMIT 1`, ancestors[0], fork["nodeId"], t["id"], origin).Scan(&instance)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !native {
		return true, nil
	}
	var busy bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_turn_items WHERE thread_id=?1 AND type IN ('command_execution','file_change','dynamic_tool','subagent') AND status IN ('pending','running','waiting')) OR EXISTS(SELECT 1 FROM orchestration_v2_projection_provider_threads WHERE `+taskProviderFilter+` AND (status='active' OR json_array_length(payload_json,'$.pendingBackgroundTasks')>0)) OR EXISTS(SELECT 1 FROM orchestration_v2_projection_provider_threads WHERE thread_id IN (SELECT value FROM json_each(?2)) AND provider_instance_id=?3 AND json_array_length(payload_json,'$.pendingBackgroundTasks')>0)`, t["id"], jsonValue(ancestors), instance).Scan(&busy)
	return !busy, err
}

// Include archived owners and resolve aliases before comparing folders in either direction.
func isolatedRestore(tx *sql.Tx, t, scope, task object) (bool, error) {
	work := rawString(t, "worktreePath")
	cwd := realOrClean(rawString(scope, "cwd"))
	if !filepath.IsAbs(work) || cwd != realOrClean(work) {
		return false, nil
	}
	paths := []string{cwd}
	for _, v := range arrayField(task, "repositories") {
		paths = append(paths, realOrClean(rawString(asObject(v), "worktreePath")))
	}
	shells, err := shellThreadRows(tx, "t.deleted_at IS NULL")
	if err != nil {
		return false, err
	}
	byID := indexRecords(shells, "id")
	for _, other := range shells {
		id := rawString(other, "id")
		if id == t["id"] {
			continue
		}
		if other["worktreePath"] == work {
			if asObject(other["lineage"])["sideChat"] == true && other["activeRunId"] == nil {
				var used bool
				if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND type IN ('command_execution','file_change','dynamic_tool'))`, id).Scan(&used); err != nil {
					return false, err
				}
				if !used {
					continue
				}
			}
			ok, err := finishedChild(tx, rawString(t, "id"), other, byID)
			if err != nil {
				return false, err
			}
			if ok {
				continue
			}
		}
		overlap, err := restoreOverlap(tx, id, paths)
		if err != nil || overlap {
			return false, err
		}
	}
	return true, nil
}
