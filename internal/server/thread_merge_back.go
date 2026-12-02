package server

import (
	"cmp"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
)

func (s *Server) mergeBack(cmd object, limits *queueCaller) (object, error) {
	source := rawString(cmd, "sourceThreadId")
	c := sidebarCommand{thread: rawString(cmd, "targetThreadId"), id: rawString(cmd, "commandId"), op: "thread.merge_back"}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if replay, err := c.replay(tx); err != nil || replay != nil {
		return replay, err
	}
	child, err := threadRow(tx, source)
	if err != nil {
		return nil, err
	}
	target, err := threadRow(tx, c.thread)
	if err != nil {
		return nil, err
	}
	for _, t := range []object{target, child} {
		if limits != nil {
			if err = limits.permit(t, true); err != nil {
				return nil, err
			}
		}
		if err = c.checkMode(s.policy, rawString(t, "runtimeMode"), false); err != nil {
			return nil, err
		}
	}
	ts := cmp.Or(rawString(cmd, "createdAt"), now())
	seq, err := threadSequence(tx, c.thread)
	if err != nil {
		return nil, err
	}
	reject := func(detail string) (object, error) { return c.reject(tx, ts, seq, c.dispatchCause(detail), detail) }
	lineage := asObject(child["lineage"])
	switch {
	case lineage["relationshipToParent"] != "fork" || lineage["parentThreadId"] != c.thread:
		return reject(fmt.Sprintf("Thread %s is not a fork of %s.", source, c.thread))
	case child["deletedAt"] != nil:
		return reject("Thread " + source + " was deleted.")
	case target["deletedAt"] != nil || target["archivedAt"] != nil:
		return reject("Thread " + c.thread + " is archived or deleted.")
	}
	var busy bool
	if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_runs WHERE thread_id=? AND status IN "+liveRunSQL+")", c.thread).Scan(&busy); err != nil {
		return nil, err
	}
	if busy {
		return reject("Finish or stop the target thread's active work and clear its queue before merging back.")
	}
	pending, err := pendingMerges(tx, c.thread)
	if err != nil {
		return nil, err
	}
	for _, prev := range pending {
		if prev["sourceThreadId"] != source {
			return reject("Thread " + c.thread + " already has pending context from another side chat or fork. Send a message there first.")
		}
	}
	point := asObject(cmd["sourcePoint"])
	run, err := forkSourceRun(tx, source, point)
	if err != nil {
		return nil, err
	}
	if run == nil {
		return reject("No stable source run was found for merge-back source " + rawString(point, "type") + ".")
	}
	if run["status"] != "completed" && run["status"] != "waiting" {
		return reject(fmt.Sprintf("Merge-back source run %s is %s; only provider-finished runs are supported.", run["id"], run["status"]))
	}
	forks, err := objects(tx, "SELECT payload_json FROM orchestration_v2_projection_context_transfers WHERE type='fork' AND source_thread_id=? AND target_thread_id=? ORDER BY rowid DESC LIMIT 1", c.thread, source)
	if err != nil {
		return nil, err
	}
	if len(forks) == 0 {
		return reject(fmt.Sprintf("No fork transfer exists between %s and %s.", c.thread, source))
	}
	from, err := transferSourcePoint(tx, run, nil)
	if err != nil {
		return nil, err
	}
	id := "context-transfer:type:merge_back:source-thread:" + launchIDPart(source) + ":target-thread:" + launchIDPart(c.thread) + ":" + uuid.NewString()
	transfer := object{
		"id": id, "type": "merge_back", "sourceThreadId": source, "targetThreadId": c.thread,
		"sourcePoint": from, "basePoint": forks[0]["sourcePoint"],
		"sourceProviderInstanceId": run["providerInstanceId"], "targetProviderInstanceId": asObject(target["modelSelection"])["instanceId"],
		"targetRunId": nil, "status": "pending", "resolution": nil, "createdBy": cmd["createdBy"], "error": nil,
		"createdAt": ts, "updatedAt": ts, "consumedAt": nil,
	}
	if run["providerThreadId"] == nil {
		transfer["error"] = "Source merge-back run has no provider thread."
	}
	var changes []threadChange
	meta := changeMeta(nil, nil, run["providerInstanceId"], nil)
	for _, prev := range pending {
		prev["status"], prev["updatedAt"], prev["error"] = "superseded", ts, "Superseded by merge-back transfer "+id+"."
		changes = append(changes, threadChange{"context-transfer.updated", ts, prev, meta, nil})
	}
	result, err := c.commitChanges(tx, append(changes, threadChange{"context-transfer.created", ts, transfer, meta, nil}), ts, seq)
	if err == nil {
		s.notify("thread/" + c.thread)
		s.notify("shell")
	}
	return result, err
}

func pendingMerges(tx *sql.Tx, target string) ([]object, error) {
	return objects(tx, "SELECT payload_json FROM orchestration_v2_projection_context_transfers WHERE target_thread_id=? AND type='merge_back' AND status='pending' ORDER BY updated_at,rowid", target)
}

func mergeDeltaSummary(transfer object, low, high int, items []object) string {
	lines := []string{"Merge-back context from forked conversation.", "Source thread: " + rawString(transfer, "sourceThreadId"), "Target thread: " + rawString(transfer, "targetThreadId"), fmt.Sprintf("Covered fork runs: %d-%d", low, high), "", "Fork delta:"}
	for _, it := range items {
		var label, value string
		switch it["type"] {
		case "user_message":
			label, value = "User", rawString(it, "text")
		case "assistant_message":
			label, value = "Assistant", rawString(it, "text")
		case "command_execution":
			label, value = "Command", rawString(it, "input")
		case "checkpoint":
			label, value = "Checkpoint", fmt.Sprintf("%d files", len(arrayField(it, "files")))
		case "file_change":
			var paths []string
			for _, v := range arrayField(it, "changes") {
				paths = append(paths, rawString(asObject(v), "path"))
			}
			label, value = "File change", cmp.Or(strings.Join(paths, ", "), rawString(it, "fileName"))
		case "handoff":
			label, value = "Handoff", cmp.Or(rawString(it, "summary"), rawString(it, "strategy"))
		default:
			continue
		}
		value = strings.Join(strings.FieldsFunc(value, func(r rune) bool { return strings.ContainsRune(jsWhitespace, r) }), " ")
		if len(utf16Prefix(value, 240)) < len(value) {
			value = utf16Prefix(value, 237) + "..."
		}
		lines = append(lines, "- "+label+": "+value)
	}
	if len(lines) == 6 {
		lines = append(lines, "- No user-visible delta items.")
	}
	return strings.Join(lines, "\n")
}

func (t *turn) prepareMergeBack(tx *sql.Tx, pending []object, provider object, ts string) (*providerHandoff, error) {
	if len(pending) == 0 {
		return nil, nil
	}
	if t.run["freshContext"] == true {
		return nil, errors.New("Send a message without /clear to apply the merged context first.")
	}
	transfer := pending[len(pending)-1]
	source := rawString(transfer, "sourceThreadId")
	run, err := forkSourceRun(tx, source, object{"type": "run", "runId": asObject(transfer["sourcePoint"])["runId"]})
	if err != nil {
		return nil, err
	}
	if run == nil {
		return nil, fmt.Errorf("Pending merge-back transfer %s has no resolvable source run.", transfer["id"])
	}
	if run["providerThreadId"] == nil {
		return nil, fmt.Errorf("Pending merge-back transfer %s has no resolvable source provider thread.", transfer["id"])
	}
	var membership string
	if err = tx.QueryRow("SELECT json_group_array(run_id) FROM orchestration_v2_projection_runs WHERE thread_id=? AND ordinal<=?", source, run["ordinal"]).Scan(&membership); err != nil {
		return nil, err
	}
	part, err := localHistorySegment(tx, object{"id": source}, membership, false)
	if err != nil {
		return nil, err
	}
	return t.branchHandoff(provider, run, transfer, part.items, part.runs, ts), nil
}
