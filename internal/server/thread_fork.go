package server

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"unicode"

	"github.com/google/uuid"
)

func forkSourceRun(tx *sql.Tx, source string, point object) (object, error) {
	query := "SELECT payload_json FROM orchestration_v2_projection_runs WHERE thread_id=?"
	args := []any{source}
	switch point["type"] {
	case "run":
		query += " AND run_id=?"
		args = append(args, point["runId"])
	case "checkpoint":
		query += " AND run_id=(SELECT run_id FROM orchestration_v2_projection_checkpoints WHERE thread_id=? AND checkpoint_id=?)"
		args = append(args, source, point["checkpointId"])
	case "latest_stable":
		query += " AND status='completed' AND json_extract(payload_json,'$.checkpointId') IS NOT NULL ORDER BY ordinal DESC LIMIT 1"
	default:
		return nil, errors.New("unknown fork source point")
	}
	rows, err := objects(tx, query, args...)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return rows[0], nil
}

func forkThreadRecord(parent, cmd, run object, ts string) object {
	child := maps.Clone(parent)
	delete(child, "delegatedFrom")
	delete(child, "workflowRun")
	delete(child, "group")
	delete(child, "activeOrderAt")
	for _, key := range []string{"titleRegeneration", "activeProviderThreadId", "archivedAt", "settledOverride", "settledAt", "snoozedUntil", "snoozedAt", "lastSnoozeWakeAt", "pinnedAt", "pinOrderKey", "activeOrderKey", "autoSettleDisabledAt", "guestShare", "lastVisitedAt", "opens", "deletedAt", "forkedFrom"} {
		child[key] = nil
	}
	links := []object{}
	for _, v := range arrayField(parent, "pullRequests") {
		link := maps.Clone(asObject(v))
		delete(link, "watch")
		links = append(links, link)
	}
	child["id"], child["title"], child["titleRenamed"] = cmd["targetThreadId"], cmp.Or(rawString(cmd, "title"), rawString(parent, "title")+" fork"), false
	child["pullRequests"], child["createdAt"], child["updatedAt"] = links, ts, ts
	child["createdBy"], child["creationSource"] = cmp.Or(rawString(cmd, "createdBy"), "user"), cmp.Or(rawString(cmd, "creationSource"), "web")
	lineage := object{"rootThreadId": asObject(parent["lineage"])["rootThreadId"], "parentThreadId": parent["id"], "relationshipToParent": "fork"}
	if cmd["sideChat"] == true {
		lineage["sideChat"] = true
	}
	child["lineage"] = lineage
	if run != nil {
		child["forkedFrom"] = object{"type": "run", "threadId": parent["id"], "runId": run["id"]}
	}
	return child
}

func forkGroup(parent object) object {
	if group := asObject(parent["group"]); group != nil {
		return group
	}
	lineage := asObject(parent["lineage"])
	if lineage["relationshipToParent"] == "subagent" || lineage["sideChat"] == true || lineage["workflowStep"] == true || parent["delegatedFrom"] != nil || parent["workflowRun"] != nil {
		return nil
	}
	words := strings.FieldsFunc(rawString(parent, "title"), func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) })
	name := strings.TrimSpace(utf16Prefix(strings.Join(words, " "), 80))
	return object{"id": uuid.NewString(), "name": cmp.Or(name, "Thread group")}
}

func (s *Server) forkThread(cmd object, limits *queueCaller) (object, error) {
	source := rawString(cmd, "sourceThreadId")
	if err := s.ensureLegacyTranscript(source); err != nil {
		return nil, err
	}
	for {
		thread, err := threadRow(s.exportReaders, source)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		worktree := rawString(thread, "worktreePath")
		release := func() {}
		if worktree != "" {
			release, err = s.worktreeLeases.acquire(s.ctx, reservationPath(worktree))
			if err != nil {
				return nil, err
			}
		}
		result, err := s.forkThreadAtWorkspace(cmd, limits, source, worktree)
		release()
		if err != errForkWorkspaceChanged {
			return result, err
		}
	}
}

var errForkWorkspaceChanged = errors.New("fork source workspace changed")

func (s *Server) forkThreadAtWorkspace(cmd object, limits *queueCaller, source, worktree string) (object, error) {
	c := sidebarCommand{thread: rawString(cmd, "targetThreadId"), id: rawString(cmd, "commandId"), op: "thread.fork"}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if replay, err := c.replay(tx); err != nil || replay != nil {
		return replay, err
	}
	parent, err := threadRow(tx, source)
	if err != nil {
		return nil, err
	}
	if rawString(parent, "worktreePath") != worktree {
		return nil, errForkWorkspaceChanged
	}
	if limits != nil {
		if err = limits.permit(parent, true); err != nil {
			return nil, err
		}
	}
	if err = c.checkMode(s.policy, rawString(parent, "runtimeMode"), false); err != nil {
		return nil, err
	}
	ts := cmp.Or(rawString(cmd, "createdAt"), now())
	reject := func(detail string) (object, error) {
		seq, err := threadSequence(tx, c.thread)
		if err != nil {
			return nil, err
		}
		return c.reject(tx, ts, seq, c.dispatchCause(detail), detail)
	}
	if parent["deletedAt"] != nil {
		return reject("Thread " + source + " was deleted.")
	}
	var exists bool
	if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_threads WHERE thread_id=?)", c.thread).Scan(&exists); err != nil {
		return nil, err
	}
	if exists {
		detail := "Thread " + c.thread + " already exists. Use a new thread id."
		seq, err := threadSequence(tx, c.thread)
		if err != nil {
			return nil, err
		}
		return c.reject(tx, ts, seq, namedCause("OrchestratorThreadAlreadyExistsError", detail, nil), detail)
	}
	point := asObject(cmd["sourcePoint"])
	run, err := forkSourceRun(tx, source, point)
	if err != nil {
		return nil, err
	}
	if cmd["sideChat"] == true {
		lin := asObject(parent["lineage"])
		if lin["sideChat"] == true {
			return reject("A side chat cannot start another side chat.")
		}
		if lin["relationshipToParent"] == "subagent" || parent["delegatedFrom"] != nil {
			return reject("A subagent cannot start a side chat.")
		}
	}
	sourcePoint := object{"threadId": source}
	instance := parent["providerInstanceId"]
	if run == nil {
		if cmd["sideChat"] != true || point["type"] != "latest_stable" {
			return reject("No stable source run was found for fork source " + rawString(point, "type") + ".")
		}
	} else {
		switch run["status"] {
		case "completed", "waiting", "failed", "interrupted", "cancelled":
		default:
			return reject(fmt.Sprintf("Fork source run %s is %s; in-progress and rolled-back runs cannot be forked.", run["id"], run["status"]))
		}
		sourcePoint, err = transferSourcePoint(tx, run, nil)
		if err != nil {
			return nil, err
		}
		instance = run["providerInstanceId"]
	}
	child := forkThreadRecord(parent, cmd, run, ts)
	transfer := object{
		"id":   "context-transfer:type:fork:source-thread:" + launchIDPart(source) + ":target-thread:" + launchIDPart(c.thread) + ":" + uuid.NewString(),
		"type": "fork", "sourceThreadId": source, "targetThreadId": c.thread,
		"sourcePoint": sourcePoint, "basePoint": nil,
		"sourceProviderInstanceId": instance, "targetProviderInstanceId": nil, "targetRunId": nil,
		"status": "pending", "resolution": nil, "createdBy": child["createdBy"], "error": nil,
		"createdAt": ts, "updatedAt": ts, "consumedAt": nil,
	}
	if asObject(sourcePoint["providerThreadRef"])["strength"] != "strong" {
		transfer["error"] = "Source provider thread does not expose a strong native thread ref."
	} else if run["status"] == "completed" || run["status"] == "waiting" {
		var usage sql.NullString
		if err = tx.QueryRow("SELECT (SELECT json_extract(payload_json,'$.tokenUsage') FROM orchestration_v2_projection_provider_turns WHERE run_attempt_id=? ORDER BY ordinal DESC LIMIT 1)", run["activeAttemptId"]).Scan(&usage); err != nil {
			return nil, err
		}
		if usage.Valid {
			var tokens object
			if err = json.Unmarshal([]byte(usage.String), &tokens); err != nil {
				return nil, err
			}
			transfer["sourceTokenUsage"] = tokens
		}
	}
	changes := []threadChange{{"thread.created", ts, child, changeMeta(nil, nil, child["providerInstanceId"], nil), child}}
	if cmd["sideChat"] != true && s.groupsEnabled() {
		if group := forkGroup(parent); group != nil {
			child["group"] = group
			if parent["group"] == nil {
				parent["group"] = group
				changes = append(changes, threadChange{"thread.tags-updated", ts, parent, changeMeta(nil, nil, parent["providerInstanceId"], nil), parent})
			}
		}
	}
	changes = append(changes, threadChange{"context-transfer.created", ts, transfer, changeMeta(nil, nil, instance, nil), nil})
	result, err := c.commitChanges(tx, changes, ts, 0)
	if err == nil && len(changes) == 3 {
		s.notify("thread/" + source)
	}
	if err == nil {
		s.notify("shell")
		s.notify("thread/" + c.thread)
	}
	return result, err
}

type nativeFork struct {
	transfer, parent object
	threadID, turnID string
	metadata         object
	transcript       string
}

func (t *turn) prepareFork() error {
	if asObject(t.thread["lineage"])["relationshipToParent"] != "fork" {
		return nil
	}
	tx, err := t.s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := objects(tx, "SELECT payload_json FROM orchestration_v2_projection_context_transfers WHERE target_thread_id=? AND type='fork' AND status='pending' LIMIT 1", t.thread["id"])
	if err != nil || len(rows) == 0 {
		return err
	}
	transfer := rows[0]
	ts := now()
	if t.run["freshContext"] == true {
		if t.run["scheduledTaskId"] != nil {
			return nil
		}
		transfer["status"], transfer["error"] = "superseded", "Superseded by a fresh session."
	} else {
		point := asObject(transfer["sourcePoint"])
		ref := asObject(point["providerThreadRef"])
		turnRef := asObject(point["providerTurnRef"])
		if (t.driver != "codex" && t.driver != "claudeAgent") || t.run["providerInstanceId"] != transfer["sourceProviderInstanceId"] || ref["driver"] != t.driver || ref["strength"] != "strong" || rawString(turnRef, "nativeId") == "" {
			return errors.New("fork requires a portable context transfer")
		}
		parents, err := objects(tx, `SELECT json_object('providerThreadId',p.provider_thread_id,'providerTurnId',p.provider_turn_id)
 FROM orchestration_v2_projection_provider_turns p JOIN orchestration_v2_projection_runs r ON r.provider_thread_id=p.provider_thread_id
 WHERE r.thread_id=? AND r.run_id=? AND r.status IN ('completed','waiting')
 AND json_extract(p.payload_json,'$.nativeTurnRef.nativeId')=? ORDER BY p.ordinal DESC LIMIT 1`, point["threadId"], point["runId"], turnRef["nativeId"])
		if err != nil {
			return err
		}
		if len(parents) == 0 {
			return errors.New("fork source provider turn is unavailable")
		}
		t.fork = &nativeFork{transfer: transfer, parent: parents[0], threadID: rawString(ref, "nativeId"), turnID: rawString(turnRef, "nativeId")}
		if t.driver == "claudeAgent" {
			if _, err := uuid.Parse(t.fork.turnID); err != nil {
				return errors.New("Claude fork source has no recorded assistant message cursor")
			}
			var budget sql.NullString
			if err := tx.QueryRow("SELECT json_extract(payload_json,'$.nativeMetadata.claudeAttachmentBudget') FROM orchestration_v2_projection_provider_threads WHERE provider_thread_id=?", parents[0]["providerThreadId"]).Scan(&budget); err != nil {
				return err
			}
			t.fork.metadata = object{}
			if budget.Valid {
				t.fork.metadata["claudeAttachmentBudget"] = json.RawMessage(budget.String)
			}
		}
		transfer["targetRunId"], transfer["targetProviderInstanceId"], transfer["error"] = t.run["id"], t.run["providerInstanceId"], nil
	}
	transfer["updatedAt"] = ts
	if err = t.writeForkTransfer(tx, transfer, ts); err != nil {
		return err
	}
	return tx.Commit()
}

func (t *turn) writeForkTransfer(tx *sql.Tx, transfer object, ts string) error {
	return storeSystemThreadChange(tx, rawString(t.thread, "id"), threadChange{"context-transfer.updated", ts, transfer, changeMeta(t.run["id"], nil, t.run["providerInstanceId"], nil), nil})
}
