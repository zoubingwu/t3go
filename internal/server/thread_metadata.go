package server

import (
	"database/sql"
	"maps"
	"slices"
	"time"
)

func (c sidebarCommand) updateMetadata(tx *sql.Tx, thread, input object, ts string) (string, object, string, error) {
	if path, ok := input["expectedWorktreePath"]; ok && path != thread["worktreePath"] {
		return "", nil, "Thread " + c.thread + " worktree changed before the metadata update could be applied.", nil
	}
	if branch, ok := input["expectedBranch"]; ok && branch != thread["branch"] {
		return "", nil, "Thread " + c.thread + " branch changed before the metadata update could be applied.", nil
	}
	if input["expectedEmpty"] == true {
		runs, err := storedObjects(tx, "OrchestrationV2RunJson", "SELECT payload_json FROM orchestration_v2_projection_runs WHERE thread_id=?", c.thread)
		if err != nil {
			return "", nil, "", err
		}
		var messages bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_messages WHERE thread_id=?)", c.thread).Scan(&messages); err != nil {
			return "", nil, "", err
		}
		if messages || len(runs) != 0 {
			return "", nil, "Thread " + c.thread + " is no longer empty.", nil
		}
	}
	if input["continuation"] != nil || input["regenerateTitle"] == true {
		return "", nil, "Unsupported thread metadata update.", nil
	}
	if value, ok := input["limitRecovery"]; ok {
		detail, err := c.configureLimitRecovery(tx, thread, asObject(value), ts)
		if detail != "" || err != nil {
			return "", nil, detail, err
		}
	}
	if title, ok := input["title"].(string); ok {
		if title != thread["title"] {
			c.provider.apply = &providerEffect{Type: applyThreadTitle, Title: title}
		}
		thread["title"], thread["titleRenamed"], thread["titleRegeneration"] = title, true, nil
	}
	if input["regenerateTitle"] == false {
		thread["titleRegeneration"] = nil
	}
	for _, field := range []string{"branch", "worktreePath"} {
		if v, ok := input[field]; ok {
			thread[field] = v
		}
	}
	if value, ok := input["linkedPullRequest"]; ok {
		replaceLegacyPullLink(thread, asObject(value), ts)
	}
	thread["updatedAt"] = ts
	return "thread.metadata-updated", thread, "", nil
}

func (c sidebarCommand) configureLimitRecovery(tx *sql.Tx, thread, update object, ts string) (string, error) {
	old := asObject(thread["limitRecovery"])
	if update == nil {
		thread["limitRecovery"] = nil
	} else {
		runs, err := storedObjects(tx, "OrchestrationV2RunJson", "SELECT payload_json FROM orchestration_v2_projection_runs WHERE thread_id=? ORDER BY ordinal", c.thread)
		if err != nil {
			return "", err
		}
		requests, err := storedObjects(tx, "OrchestrationV2RuntimeRequestJson", "SELECT payload_json FROM orchestration_v2_projection_runtime_requests WHERE thread_id=?", c.thread)
		if err != nil {
			return "", err
		}
		run, _ := latestAndQueuedRuns(runs)
		items, err := storedObjects(tx, "OrchestrationV2TurnItemJson", "SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND type='error' ORDER BY ordinal,turn_item_id", c.thread)
		if err != nil {
			return "", err
		}
		failure := latestRootFailure(items, run)
		reset, valid := legacyTime(rawString(update, "resetAt"))
		now, _ := legacyTime(ts)
		if valid && reset <= now && update["snooze"] == true {
			return "The reset time has passed. Retry the thread manually.", nil
		}
		if thread["settledOverride"] == "settled" {
			return "The thread is settled. Un-settle it to resume at the reset.", nil
		}
		ended := rawString(run, "completedAt")
		if ended == "" {
			ended = rawString(run, "requestedAt")
		}
		at, _ := legacyTime(ended)
		pending := slices.ContainsFunc(requests, func(r object) bool { return r["status"] == "pending" })
		if !valid || thread["archivedAt"] != nil || run["status"] != "failed" || run["id"] != update["runId"] || failure["class"] != "usage_limit" || failure["resetAt"] != update["resetAt"] || reset <= at || pending {
			return "The provider limit changed before recovery could be configured.", nil
		}
		value := maps.Clone(update)
		value["requestId"] = c.id
		for _, field := range []string{"autoResume", "snooze"} {
			if value[field] == nil {
				value[field] = old["runId"] == update["runId"] && old["resetAt"] == update["resetAt"] && old[field] == true
			}
		}
		thread["limitRecovery"] = value
		if value["snooze"] == true && reset > now {
			thread["snoozedUntil"], thread["snoozedAt"] = iso(time.UnixMilli(reset)), ts
			return "", nil
		}
	}
	if old["snooze"] == true {
		reset, ok := legacyTime(rawString(old, "resetAt"))
		wake, hasWake := legacyTime(rawString(thread, "snoozedUntil"))
		if ok && hasWake && wake == reset {
			wakeThread(thread, ts)
		}
	}
	return "", nil
}
