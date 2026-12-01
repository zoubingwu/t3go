package server

import (
	"database/sql"
	"errors"
	"path/filepath"
)

type deletionReceiptError string

func (reason deletionReceiptError) Error() string { return string(reason) }

func (s *Server) deleteProjectThreads(command, project string) error {
	// Each child commits independently. A retry picks up the surviving children.
	ids, err := queryIDs(s.ctx, s.db, `SELECT thread_id FROM orchestration_v2_projection_threads
 WHERE project_id=?1 AND deleted_at IS NULL AND EXISTS(SELECT 1 FROM projection_projects WHERE project_id=?1 AND deleted_at IS NULL)
 ORDER BY julianday(created_at) DESC, archived_at IS NOT NULL, updated_at, thread_id`, project)
	if err != nil {
		return projectOperation(command, project, "list-threads", sqliteFailure(err))
	}
	for _, thread := range ids {
		c := sidebarCommand{id: command + ":delete-thread:" + thread, thread: thread, op: "thread.delete"}
		if err := s.deleteProjectThread(c, project); err != nil {
			var refusal deletionReceiptError
			if errors.As(err, &refusal) {
				return projectOperation(command, project, "delete-thread", refusal.Error())
			}
			cause := projectErrorCause(err)
			if cause["name"] == "OrchestratorDispatchError" {
				return projectOperation(command, project, "delete-thread", cause["cause"])
			}
			return projectOperation(command, project, "delete-thread", cause)
		}
	}
	return nil
}

func (s *Server) deleteProjectThread(c sidebarCommand, project string) error {
	lock := s.lockQueue(c.thread)
	defer lock.Unlock()
	if err := s.ensureLegacyTranscript(c.thread); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(s.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var raw []byte
	err = tx.QueryRow("SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id=? AND project_id=? AND deleted_at IS NULL", c.thread, project).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	thread := asObject(decodeStoredJSON("OrchestrationV2AppThreadJson", raw))
	if thread == nil {
		return c.schemaFailure(&projectionSchemaError{"OrchestrationV2AppThreadJson", raw}, false)
	}
	var op, owner, status string
	var reason sql.NullString
	err = tx.QueryRow("SELECT command_type,aggregate_id,status,error FROM orchestration_command_receipts WHERE command_id=?", c.id).Scan(&op, &owner, &status, &reason)
	if err == nil {
		if op != c.op || owner != c.thread {
			return deletionReceiptError("The thread deletion command ID belongs to a different command.")
		}
		if status == "rejected" {
			if reason.Valid {
				return deletionReceiptError(reason.String)
			}
			return deletionReceiptError("Thread deletion was previously rejected.")
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	stamp := now()
	p := object{}
	if err = loadCollections(tx, c.thread, p, "runs", "attempts", "nodes", "runtimeRequests", "subagents", "providerSessions"); err != nil {
		var invalid *projectionSchemaError
		if errors.As(err, &invalid) {
			return c.schemaFailure(invalid, true)
		}
		return err
	}
	attachments, err := deletionAttachmentIDs(s.ctx, tx, c.thread)
	if err != nil {
		return err
	}
	changes := threadDeletionChanges(thread, p, stamp)
	if _, err = c.recordChanges(tx, changes, stamp, 0); err != nil {
		return err
	}
	for _, kind := range []string{"scheduled-tasks.cleanup", "terminal.cleanup", "preview.cleanup", "attachment.cleanup", "thread-content.purge"} {
		req := object{"type": kind}
		if kind == "attachment.cleanup" {
			if len(attachments) == 0 {
				continue
			}
			req["attachmentIds"] = attachments
		}
		if err = enqueueLocalEffect(tx, c, kind, req, "", stamp); err != nil {
			return c.writeFailure("outbox", changes[len(changes)-1].kind, err, len(changes))
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.wakeEffects()
	s.signalStream("thread/"+c.thread, false)
	s.signalStream("shell", false)
	return nil
}

func threadDeletionChanges(t, p object, ts string) []threadChange {
	t["updatedAt"], t["deletedAt"], t["titleRegeneration"] = ts, ts, nil
	plan := threadSettlement{thread: t, changes: []threadChange{{"thread.deleted", ts, t, changeMeta(nil, nil, t["providerInstanceId"], nil), t}}}
	runs := p["runs"].([]object)
	active := map[string]object{}
	for _, run := range runs {
		switch run["status"] {
		case "preparing", "queued", "starting", "running", "waiting":
			active[rawString(run, "id")] = run
			run["status"], run["queuePosition"], run["completedAt"] = "cancelled", nil, ts
			plan.add("run.updated", ts, run, changeMeta(run["id"], nil, run["providerInstanceId"], nil))
		}
	}
	for _, a := range p["attempts"].([]object) {
		if run := active[rawString(a, "runId")]; run != nil && (a["status"] == "pending" || a["status"] == "running") {
			a["status"], a["completedAt"] = "cancelled", ts
			plan.add("run-attempt.updated", ts, a, changeMeta(run["id"], a["rootNodeId"], run["providerInstanceId"], nil))
		}
	}
	for _, n := range p["nodes"].([]object) {
		if run := active[rawString(n, "runId")]; run != nil && openWork(n) {
			n["status"], n["completedAt"] = "cancelled", ts
			plan.add("node.updated", ts, n, changeMeta(run["id"], n["id"], run["providerInstanceId"], nil))
		}
	}
	for _, req := range p["runtimeRequests"].([]object) {
		if req["status"] == "pending" {
			req["status"], req["resolvedAt"] = "cancelled", ts
			req["responseCapability"] = object{"type": "not_resumable", "reason": "The thread was deleted."}
			plan.add("runtime-request.updated", ts, req, changeMeta(nil, req["nodeId"], nil, nil))
		}
	}
	tasks := p["subagents"].([]object)
	seen := map[string]bool{}
	byID := indexRecords(runs, "id")
	dispose := func(id string) {
		if run := byID[id]; run != nil && !seen[id] {
			seen[id] = true
			plan.disposeCompletion(run, tasks, nil, ts, "disposed")
		}
	}
	for _, run := range runs {
		if run["delegatedCompletion"] != nil {
			dispose(rawString(run, "id"))
		}
	}
	for _, task := range tasks {
		if task["origin"] == "app_owned" {
			dispose(rawString(task, "runId"))
		}
	}
	for _, session := range p["providerSessions"].([]object) {
		if session["status"] != "stopped" {
			plan.add("provider-session.detached", ts, object{"providerSessionId": session["id"], "detachedAt": ts, "reason": "Thread deleted."}, changeMeta(nil, nil, session["providerInstanceId"], session["driver"]))
		}
	}
	return plan.changes
}

func (s *Server) cleanDeletedThread(thread, kind string) error {
	switch kind {
	case "scheduled-tasks.cleanup":
		tx, err := s.db.BeginTx(s.ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err = tx.Exec("DELETE FROM scheduled_task_webhook_deliveries WHERE task_id IN (SELECT task_id FROM scheduled_tasks WHERE thread_id=?)", thread); err != nil {
			return err
		}
		if _, err = tx.Exec("DELETE FROM scheduled_tasks WHERE thread_id=?", thread); err != nil {
			return err
		}
		return tx.Commit()
	case "terminal.cleanup":
		s.terminals.mu.Lock()
		defer s.terminals.mu.Unlock()
		s.terminals.closeThread(thread, true)
	case "thread-content.purge":
		return withMaintenanceDB(s.ctx, filepath.Join(s.dir, "statev2.sqlite"), "rw", func(conn *sql.Conn) error {
			if _, err := conn.ExecContext(s.ctx, "PRAGMA busy_timeout=5000"); err != nil {
				return err
			}
			return purgeThreadCandidates(s.ctx, projectionMaintenance{conn, func() {}}, now(), thread)
		})
	}
	return nil
}
