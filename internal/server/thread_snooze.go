package server

import (
	"database/sql"
	"math"
	"slices"
	"time"
)

func (c sidebarCommand) snoozeTime(tx *sql.Tx, input object, ts string) (wake, detail string, err error) {
	runs, err := storedObjects(tx, "OrchestrationV2RunJson", "SELECT payload_json FROM orchestration_v2_projection_runs WHERE thread_id=? ORDER BY ordinal", c.thread)
	if err != nil {
		return "", "", err
	}
	requests, err := storedObjects(tx, "OrchestrationV2RuntimeRequestJson", "SELECT payload_json FROM orchestration_v2_projection_runtime_requests WHERE thread_id=? ORDER BY created_at,runtime_request_id", c.thread)
	if err != nil {
		return "", "", err
	}

	until := rawString(input, "snoozedUntil")
	at, ok := legacyTime(until)
	now, _ := legacyTime(ts)
	if !ok || at <= now {
		return "", "Thread " + c.thread + " snooze wake time " + until + " is not in the future.", nil
	}
	for _, r := range requests {
		if r["status"] == "pending" && r["kind"] != "user_input" {
			return "", "Thread " + c.thread + " has a pending approval and cannot be snoozed.", nil
		}
	}
	latest, queued := latestAndQueuedRuns(runs)
	if len(queued) > 0 {
		allowed, err := canSnoozeQueue(tx, c.thread, queued, latest)
		if err != nil {
			return "", "", err
		}
		if !allowed {
			return "", "Thread " + c.thread + " has a queued run and cannot be snoozed.", nil
		}
	}
	return iso(time.UnixMilli(at)), "", nil
}

func latestAndQueuedRuns(runs []object) (object, []object) {
	var queued []object
	var latest object
	lastEnd := int64(math.MinInt64)
	for _, r := range runs {
		switch r["status"] {
		case "queued":
			queued = append(queued, r)
			continue
		case "cancelled":
			if r["startedAt"] == nil {
				continue
			}
		}
		end := int64(math.MaxInt64)
		if r["completedAt"] != nil {
			end, _ = legacyTime(rawString(r, "completedAt"))
		}
		// Runs are read in ordinal order. A tie goes to the higher ordinal.
		if end >= lastEnd {
			latest, lastEnd = r, end
		}
	}
	return latest, queued
}

// Notifications and delegated completions do not block a snooze. A user
// message can wait only when its provider hit the limit on the last executed run.
func canSnoozeQueue(tx *sql.Tx, id string, queued []object, latest object) (bool, error) {
	ids := cohortIDs(queued, "userMessageId")
	messages, err := storedObjects(tx, "OrchestrationV2ConversationMessageJson", `SELECT payload_json FROM orchestration_v2_projection_messages WHERE thread_id=? AND message_id IN (SELECT value FROM json_each(?)) ORDER BY created_at,message_id`, id, jsonValue(ids))
	if err != nil {
		return false, err
	}
	automatic := map[string]bool{}
	for _, m := range messages {
		if m["notification"] != nil || m["delegatedCompletion"] != nil {
			automatic[rawString(m, "id")] = true
		}
	}
	queued = slices.DeleteFunc(queued, func(r object) bool { return automatic[rawString(r, "userMessageId")] })
	if len(queued) == 0 {
		return true, nil
	}
	if latest["status"] != "failed" {
		return false, nil
	}
	for _, r := range queued {
		if r["providerInstanceId"] != latest["providerInstanceId"] {
			return false, nil
		}
	}
	failure, err := rootQueueFailure(tx, id, latest)
	if err != nil || failure["class"] != "usage_limit" {
		return false, err
	}
	return queueSessionMatches(tx, id, rawString(latest, "providerInstanceId"), failure)
}

func rootQueueFailure(tx *sql.Tx, id string, latest object) (object, error) {
	items, err := storedObjects(tx, "OrchestrationV2TurnItemJson", `SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND run_id=? AND type='error' ORDER BY ordinal,turn_item_id`, id, latest["id"])
	if err != nil {
		return nil, err
	}
	return latestRootFailure(items, latest), nil
}

func latestRootFailure(items []object, latest object) object {
	var last object
	for _, it := range items {
		if it["type"] != "error" || it["status"] != "failed" || it["runId"] != latest["id"] || it["nodeId"] != latest["rootNodeId"] {
			continue
		}
		if last == nil || newerOrEqualDate(it, last, "updatedAt") {
			last = it
		}
	}
	return asObject(last["failure"])
}

func queueSessionMatches(tx *sql.Tx, id, instance string, failure object) (bool, error) {
	sessions, err := storedObjects(tx, "OrchestrationV2ProviderSessionJson", `SELECT payload_json FROM orchestration_v2_projection_provider_sessions WHERE provider_session_id IN (SELECT provider_session_id FROM orchestration_v2_projection_provider_session_bindings WHERE thread_id=?) ORDER BY updated_at,provider_session_id`, id)
	if err != nil {
		return false, err
	}
	var session object
	for _, s := range sessions {
		if s["providerInstanceId"] == instance && (session == nil || !newerOrEqualDate(session, s, "updatedAt")) {
			session = s
		}
	}
	return session["lastError"] == nil || session["lastError"] == failure["message"], nil
}

func newerOrEqualDate(a, b object, key string) bool {
	left, _ := legacyTime(rawString(a, key))
	right, _ := legacyTime(rawString(b, key))
	return left >= right
}
