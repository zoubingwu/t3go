package server

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"slices"
	"strings"
	"time"
)

//go:embed mcp_thread_read_tool.json
var mcpThreadReadSchema []byte

func mcpReadFailure(id string) error {
	return &mcpRefusal{"orchestration_error", "Failed to load orchestration projection for thread " + id + "."}
}

func mcpInt(args object, key string, fallback, ceiling int) int {
	if v, ok := args[key].(float64); ok {
		return int(min(v, float64(ceiling)))
	}
	return fallback
}

type mcpReadWindow struct {
	rows                             []object
	hasMore, hasEarlier, newestFirst bool
}

func mcpTimelineWindow(all []object, args object) mcpReadWindow {
	limit := mcpInt(args, "limit", 10, 100)
	after := mcpInt(args, "afterPosition", -1, len(all))
	before := mcpInt(args, "beforePosition", len(all), len(all))
	w := mcpReadWindow{newestFirst: args["beforePosition"] != nil || args["afterPosition"] == nil}
	id := str(args, "itemId")
	for _, row := range all {
		item := asObject(row["item"])
		if id != "" {
			if row["sourceItemId"] == id {
				w.rows = append(w.rows, row)
			}
			continue
		}
		if args["view"] != "activity" && item["type"] != "user_message" && item["type"] != "assistant_message" && item["type"] != "proposed_plan" {
			continue
		}
		position := row["position"].(int)
		switch {
		case position <= after:
			w.hasEarlier = true
		case position >= before:
			w.hasMore = true
		default:
			w.rows = append(w.rows, row)
		}
	}
	if len(w.rows) > limit {
		if w.newestFirst {
			w.rows = w.rows[len(w.rows)-limit:]
			w.hasEarlier = true
		} else {
			w.rows = w.rows[:limit]
			w.hasMore = true
		}
	}
	return w
}

func mcpReadRuns(tx *sql.Tx, id string, limit int) ([]object, error) {
	return objects(tx, `SELECT json_set(r.payload_json,'$.executedModel',
 (SELECT json_extract(t.payload_json,'$.model') FROM orchestration_v2_projection_provider_turns t
 WHERE t.thread_id=r.thread_id AND t.run_attempt_id=json_extract(r.payload_json,'$.activeAttemptId')
 ORDER BY t.ordinal DESC,t.provider_thread_id LIMIT 1)) FROM orchestration_v2_projection_runs r
 WHERE r.thread_id=? ORDER BY r.ordinal DESC LIMIT ?`, id, limit)
}

func mcpRunSummary(run object) json.RawMessage {
	model := asObject(run["modelSelection"])
	r := object{"runId": run["id"], "ordinal": run["ordinal"], "status": run["status"], "providerInstanceId": model["instanceId"], "model": model["model"], "executedModel": run["executedModel"]}
	if run["executedModel"] == nil {
		delete(r, "executedModel")
	}
	for _, key := range []string{"requestedAt", "startedAt", "completedAt"} {
		r[key] = nil
		if run[key] != nil {
			r[key] = legacyDate(run[key], rawString(run, key))
		}
	}
	return json.RawMessage(orderedIdentityJSON(r, "runId", "ordinal", "status", "providerInstanceId", "model", "executedModel", "requestedAt", "startedAt", "completedAt"))
}

func (s *Server) mcpReadDetail(tx *sql.Tx, caller mcpCaller, t object, runs []object, total int, first bool) (json.RawMessage, error) {
	id := rawString(t, "id")
	t["snoozed"] = mcpListedSnooze(t, time.Now().UnixMilli())
	var activeID, activeStatus *string
	var runCount, requests int
	err := tx.QueryRow(`SELECT (SELECT count(*) FROM orchestration_v2_projection_runs WHERE thread_id=?1),
 (SELECT count(*) FROM orchestration_v2_projection_runtime_requests WHERE thread_id=?1 AND status='pending'),
 a.run_id,a.status FROM (SELECT 1) LEFT JOIN orchestration_v2_projection_runs a ON a.run_id=(
 SELECT run_id FROM orchestration_v2_projection_runs WHERE thread_id=?1 AND status IN ('preparing','starting','running','waiting') ORDER BY ordinal DESC LIMIT 1)`, id).Scan(&runCount, &requests, &activeID, &activeStatus)
	if err != nil {
		return nil, err
	}
	t["latestRunId"], t["status"], t["activityRunStatus"], t["activeRunId"] = nil, "idle", nil, activeID
	if len(runs) > 0 {
		t["latestRunId"], t["status"] = runs[0]["id"], runs[0]["status"]
	}
	if activeStatus != nil {
		t["activityRunStatus"] = *activeStatus
	}
	t["status"] = mcpListedStatus(t)
	s.prepareMcpThread(caller, t)
	if t["pullRequestCount"] == 0 {
		delete(t, "pullRequestCount")
	}
	if !first || t["openPullRequestCount"] == 0 {
		delete(t, "pullRequests")
		delete(t, "openPullRequestCount")
	}
	for _, key := range []string{"titleRegeneration", "lastTitleRegeneration"} {
		p := asObject(t[key])
		t[key] = nil
		if p != nil {
			fields := strings.Fields("requestId startedAt")
			if key == "lastTitleRegeneration" {
				fields = strings.Fields("status message requestId completedAt")
			}
			date := fields[len(fields)-1]
			p[date] = legacyDate(p[date], rawString(p, date))
			t[key] = json.RawMessage(orderedIdentityJSON(p, fields...))
		}
	}
	if t["lastTitleRegeneration"] == nil {
		delete(t, "lastTitleRegeneration")
	}
	for _, key := range []string{"pinned", "blockedOnThreadWait"} {
		if t[key] != true {
			delete(t, key)
		}
	}
	if len(t["pendingBackgroundTasks"].([]json.RawMessage)) == 0 {
		delete(t, "pendingBackgroundTasks")
	}
	t["archived"], t["runCount"], t["pendingRequestCount"], t["itemCount"] = t["archivedAt"] != nil, runCount, requests, total
	return json.RawMessage(orderedIdentityJSON(t, strings.Fields("threadId projectId title link createdBy creationSource status latestRunId activeRunId providerInstanceId model runtimeMode interactionMode linkedPullRequest pullRequests pullRequestCount openPullRequestCount titleRegeneration lastTitleRegeneration branch worktreePath parentThreadId relationshipToParent delegatedFrom runCount itemCount pendingRequestCount archived settled settledAt snoozed snoozedUntil pinned group blockedOnThreadWait pendingBackgroundTasks createdAt updatedAt")...)), nil
}

func (s *Server) mcpThreadRead(ctx context.Context, caller mcpCaller, args, settings object) (object, error) {
	id := strings.Trim(rawString(args, "threadId"), jsWhitespace)
	if err := s.ensureLegacyTranscript(id); err != nil {
		return nil, err
	}
	tx, err := s.exportReaders.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	shells, err := shellThreadRows(tx, "t.thread_id=?", id)
	if err != nil {
		return nil, err
	}
	if len(shells) == 0 {
		var parent object
		if caller.thread != "" {
			parent, _ = threadRow(tx, caller.thread)
		}
		link := caller.queueLimits(parent).link
		showLinks := caller.Peer != 1 && (link == nil || link["access"] == "full-access")
		return s.mcpMissingThread(tx, id, "Thread "+id+" is no longer available.", showLinks), nil
	}
	idx, err := readHistoryIndex(tx, id, map[string]bool{})
	if err != nil {
		return nil, err
	}
	all := idx["visibleTurnItems"].([]object)
	window := mcpTimelineWindow(all, args)
	runs, err := mcpReadRuns(tx, id, max(1, mcpInt(args, "runLimit", 1, 50)))
	if err != nil {
		return nil, err
	}
	first := args["afterPosition"] == nil && args["itemId"] == nil && mcpInt(args, "beforePosition", len(all), len(all)) == len(all)
	detail, err := s.mcpReadDetail(tx, caller, shells[0], runs, len(all), first)
	if err != nil {
		return nil, err
	}
	if args["runLimit"] == nil && !first || args["runLimit"] == float64(0) {
		runs = nil
	}
	recent := make([]json.RawMessage, 0, len(runs))
	for _, r := range runs {
		recent = append(recent, mcpRunSummary(r))
	}
	envelope := object{"thread": detail, "recentRuns": recent, "items": []json.RawMessage{}, "nextPosition": nil, "hasMore": false, "note": "Some items are cut off (`textTruncated`). For the rest, raise `maxCharsPerItem`, or read again with that `itemId` and `textOffset=nextTextOffset`."}
	if window.hasEarlier {
		envelope["earlierPosition"] = 0
	}
	fields := strings.Fields("thread recentRuns items nextPosition hasMore earlierPosition note")
	budget := max(15000, 30000-len(orderedIdentityJSON(envelope, fields...)))
	delete(envelope, "earlierPosition")
	truncated := false
	if window.newestFirst {
		slices.Reverse(window.rows)
	}
	items := make([]json.RawMessage, 0, len(window.rows))
	var firstPos, lastPos any
	for _, row := range window.rows {
		entry, err := mcpTimelineEntry(tx, row, args)
		if err != nil {
			return nil, err
		}
		raw := entry.render(entry.chars, entry.title)
		if len(raw) > budget {
			if len(items) > 0 {
				break
			}
			raw = entry.fit(budget)
		}
		truncated = truncated || entry.row["textTruncated"] == true
		items = append(items, raw)
		budget -= len(raw) + 1
		if firstPos == nil {
			firstPos = row["position"]
		}
		lastPos = row["position"]
	}
	if window.newestFirst {
		slices.Reverse(items)
		firstPos, lastPos = lastPos, firstPos
	}
	if !truncated {
		delete(envelope, "note")
	}
	trimmed := len(items) < len(window.rows)
	envelope["items"], envelope["nextPosition"], envelope["hasMore"] = items, lastPos, window.hasMore || (!window.newestFirst && trimmed)
	if firstPos != nil && (window.hasEarlier || window.newestFirst && trimmed) {
		envelope["earlierPosition"] = firstPos
	}
	tasks, err := readPageTasks(tx, caller, asObject(idx["thread"]), items, mcpInt(args, "textOffset", 0, 1) > 0)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	for _, task := range tasks {
		if err := s.acknowledgeTask(ctx, caller, task); err != nil {
			return nil, err
		}
	}
	return mcpToolResult(orderedIdentityJSON(envelope, fields...)), nil
}
