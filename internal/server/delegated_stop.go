package server

import (
	"database/sql"
	"errors"
	"github.com/google/uuid"
	"maps"
	"slices"
)

// Multiple tasks can name one child. A receipt protects each child stop on worker retry.
func (s *Server) stopDelegatedTree(thread, command string, reason any, seen map[string]bool) error {
	if seen[thread] {
		return nil
	}
	seen[thread] = true
	tasks, err := storedObjects(s.exportReaders, "OrchestrationV2SubagentJson", "SELECT payload_json FROM orchestration_v2_projection_subagents WHERE thread_id=? AND origin='app_owned' ORDER BY coalesce(started_at,''),subagent_id", thread)
	if err != nil {
		return err
	}
	active := map[string]bool{}
	for _, task := range tasks {
		if activeTask(task) {
			active[rawString(task, "childThreadId")] = true
		}
	}
	var failures []error
	for _, task := range tasks {
		child := rawString(task, "childThreadId")
		if child == "" {
			if task["remoteChild"] != nil {
				err := s.stopRemoteTask(thread, command, task, reason)
				if err == nil {
					err = s.ackMissingRemoteStop(thread, rawString(task, "id"))
				}
				if err != nil {
					failures = append(failures, err)
				}
			}
			continue
		}
		if seen[child] {
			continue
		}
		doStop := active[child]
		if !doStop {
			doStop, err = s.childNeedsStop(child)
		}
		if err == nil && doStop {
			cmd := object{"type": "thread.stop", "commandId": command + ":stop:" + child, "threadId": child, "stopDelegatedTasks": false}
			if reason != nil {
				cmd["reason"] = reason
			}
			_, err = s.changeThreadSidebar(cmd)
		}
		if err == nil {
			err = s.stopDelegatedTree(child, command, reason, seen)
		}
		if err != nil {
			failures = append(failures, err)
			err = nil
		}
	}
	return errors.Join(failures...)
}

func activeTask(task object) bool {
	return slices.Contains([]string{"pending", "starting", "running", "waiting"}, rawString(task, "status"))
}

func (s *Server) childNeedsStop(child string) (bool, error) {
	tx, err := s.exportReaders.BeginTx(s.ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	t, err := threadRow(tx, child)
	if err != nil || t["deletedAt"] != nil {
		return false, err
	}
	rec := asObject(t["limitRecovery"])
	if rec["autoResume"] == true {
		return true, nil
	}
	var work bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_runs WHERE thread_id=?1 AND (status IN ('preparing','starting','running','queued') OR json_type(payload_json,'$.delegatedCompletion.delivery')='object'))
 OR EXISTS(SELECT 1 FROM orchestration_v2_projection_subagents WHERE thread_id=?1 AND ((status IN ('pending','starting','running','waiting') AND (origin='app_owned' OR run_id IS NOT NULL)) OR (origin='app_owned' AND run_id IS NOT NULL AND coalesce(completion_delivery_state,'') NOT IN ('acknowledged','delivered','disposed'))))
 OR EXISTS(SELECT 1 FROM orchestration_v2_projection_turn_items WHERE thread_id=?1 AND type='link_request' AND status IN ('pending','running','waiting') AND json_extract(payload_json,'$.linkStatus')='pending')`, child).Scan(&work)
	if err != nil || work {
		return work, err
	}
	runs, err := storedObjects(tx, "OrchestrationV2RunJson", "SELECT payload_json FROM orchestration_v2_projection_runs WHERE thread_id=? AND status!='queued' ORDER BY ordinal DESC LIMIT 1", child)
	if err != nil {
		return false, err
	}
	if len(runs) > 0 {
		r := runs[0]
		if r["status"] == "cancelled" || r["status"] == "failed" && (r["restartContinuationOfRunId"] != nil || rec["runId"] != r["id"] || rec["autoResume"] != false) {
			return true, nil
		}
		t["latestRunId"], t["status"] = r["id"], r["status"]
	}
	for _, link := range arrayField(t, "pullRequests") {
		if asObject(link)["watch"] != nil {
			return true, nil
		}
	}
	records, err := loadShellWork(tx, []object{t})
	if err != nil {
		return false, err
	}
	return len(records[child].pending(t)) > 0, nil
}

// The parent records the stop locally. The linked-environment follower consumes this state.
func (s *Server) stopRemoteTask(thread, command string, snapshot object, reason any) error {
	c := sidebarCommand{thread: thread, id: command + ":stop:" + rawString(snapshot, "id"), op: "delegated_task.remote.complete"}
	tx, err := s.db.BeginTx(s.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if replay, err := c.replay(tx); err != nil || replay != nil {
		return err
	}
	rows, err := storedObjects(tx, "OrchestrationV2SubagentJson", "SELECT payload_json FROM orchestration_v2_projection_subagents WHERE thread_id=? AND subagent_id=?", thread, snapshot["id"])
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return sql.ErrNoRows
	}
	task := rows[0]
	ts := now()
	meta := changeMeta(task["runId"], task["id"], nil, task["driver"])
	var changes []threadChange
	if task["result"] != nil {
		if snapshot["result"] != nil {
			c.op = "delegated_task.remote.stop"
		}
		remote := maps.Clone(asObject(task["remoteChild"]))
		count, _ := remote["stopCount"].(float64)
		remote["stoppedThere"], remote["stopCount"] = false, count+1
		task["remoteChild"], task["updatedAt"] = remote, ts
		changes = append(changes, threadChange{"subagent.updated", ts, task, meta, nil})
	} else {
		result := "Stopped with its parent."
		if r, ok := reason.(string); ok {
			result = "Stopped with its parent: " + r
		}
		task["result"], task["status"], task["completedAt"], task["updatedAt"] = result, "interrupted", ts, ts
		if d := asObject(task["completionDelivery"]); d["state"] != "delivered" && d["state"] != "acknowledged" {
			task["completionDelivery"] = object{"state": "disposed", "observedByRunId": nil}
		}
		changes = append(changes, threadChange{"subagent.updated", ts, task, meta, nil})
		for _, part := range []struct{ kind, schema, query string }{
			{"node.updated", "OrchestrationV2ExecutionNodeJson", "SELECT payload_json FROM orchestration_v2_projection_nodes WHERE thread_id=? AND node_id=?"},
			{"turn-item.updated", "OrchestrationV2TurnItemJson", `SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND node_id=? AND type='subagent' ORDER BY ordinal LIMIT 1`},
		} {
			rows, err := storedObjects(tx, part.schema, part.query, thread, task["id"])
			if err != nil {
				return err
			}
			for _, p := range rows {
				p["status"], p["completedAt"] = "interrupted", ts
				if part.kind == "turn-item.updated" {
					p["result"], p["updatedAt"] = result, ts
				}
				changes = append(changes, threadChange{part.kind, ts, p, changeMeta(p["runId"], task["id"], nil, task["driver"]), nil})
			}
		}
	}
	seq, err := threadSequence(tx, thread)
	if err != nil {
		return err
	}
	if _, err = c.commitChanges(tx, changes, ts, seq); err == nil {
		s.signalStream("thread/"+thread, false)
		s.signalStream("shell", false)
	}
	return err
}

const missingStopLink = `s.origin='app_owned' AND s.child_thread_id IS NULL AND json_type(s.payload_json,'$.remoteChild')='object' AND json_type(s.payload_json,'$.result')='text' AND (json_type(s.payload_json,'$.remoteChild.stoppedThere')='false' OR (s.status IN ('cancelled','interrupted') AND json_type(s.payload_json,'$.remoteChild.stoppedThere') IS NOT 'true')) AND NOT EXISTS (SELECT 1 FROM peer_environment_links l WHERE l.environment_id=json_extract(s.payload_json,'$.remoteChild.environmentId'))`

func (s *Server) recoverMissingRemoteStops() error {
	rows, err := s.exportReaders.QueryContext(s.ctx, "SELECT thread_id,subagent_id FROM orchestration_v2_projection_subagents s WHERE "+missingStopLink+" ORDER BY thread_id,subagent_id")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var thread, id string
		if err = rows.Scan(&thread, &id); err != nil {
			return err
		}
		if err = s.ackMissingRemoteStop(thread, id); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (s *Server) ackMissingRemoteStop(thread, id string) error {
	tx, err := s.db.BeginTx(s.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	tasks, err := storedObjects(tx, "OrchestrationV2SubagentJson", "SELECT payload_json FROM orchestration_v2_projection_subagents s WHERE subagent_id=? AND thread_id=? AND "+missingStopLink, id, thread)
	if err != nil || len(tasks) == 0 {
		return err
	}
	task := tasks[0]
	asObject(task["remoteChild"])["stoppedThere"] = true
	ts := now()
	task["updatedAt"] = ts
	c := sidebarCommand{id: "command:remote-task-complete:" + id + ":" + uuid.NewString(), thread: thread, op: "delegated_task.remote.complete"}
	meta := changeMeta(task["runId"], id, nil, task["driver"])
	_, err = c.commitChanges(tx, []threadChange{{"subagent.updated", ts, task, meta, nil}}, ts, 0)
	if err == nil {
		s.signalStream("thread/"+thread, false)
		s.signalStream("shell", false)
	}
	return err
}
