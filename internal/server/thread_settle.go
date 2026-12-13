package server

import (
	"database/sql"
	"slices"
)

type threadSettlement struct {
	tx                     *sql.Tx
	thread                 object
	runs, requests, queued []object
	work                   shellWork
	messages               map[string]object
	changes                []threadChange
}

func (s *threadSettlement) read(schema, query string, args ...any) ([]object, error) {
	return storedObjects(s.tx, schema, query, append([]any{s.thread["id"]}, args...)...)
}

func (c sidebarCommand) autoSettleGuard(tx *sql.Tx, thread, input object, ts string) (string, error) {
	updated, _ := legacyTime(rawString(thread, "updatedAt"))
	snapshot, _ := legacyTime(rawString(input, "snapshotAt"))
	if thread["settledOverride"] != nil || updated > snapshot {
		return "Thread " + c.thread + " changed before automatic settlement.", nil
	}
	runs, err := storedObjects(tx, "OrchestrationV2RunJson", "SELECT payload_json FROM orchestration_v2_projection_runs WHERE thread_id=? ORDER BY ordinal", c.thread)
	if err != nil {
		return "", err
	}
	latest, queued := latestAndQueuedRuns(runs)
	if ended, ok := legacyTime(rawString(latest, "completedAt")); ok && len(queued) > 0 {
		now, _ := legacyTime(ts)
		const grace = 120_000
		if delta := now - ended; delta > -grace && delta < grace {
			return "Thread " + c.thread + " has a queued run that may still start.", nil
		}
	}
	return "", nil
}

func (c sidebarCommand) settle(tx *sql.Tx, t, input object) ([]threadChange, string, error) {
	s := threadSettlement{tx: tx, thread: t, messages: map[string]object{}}
	var err error
	s.runs, err = s.read("OrchestrationV2RunJson", "SELECT payload_json FROM orchestration_v2_projection_runs WHERE thread_id=? ORDER BY ordinal")
	if err != nil {
		return nil, "", err
	}
	s.requests, err = s.read("OrchestrationV2RuntimeRequestJson", "SELECT payload_json FROM orchestration_v2_projection_runtime_requests WHERE thread_id=? ORDER BY created_at,runtime_request_id")
	if err != nil {
		return nil, "", err
	}
	s.work.providers, err = s.read("OrchestrationV2ProviderThreadJson", "SELECT payload_json FROM orchestration_v2_projection_provider_threads WHERE thread_id=? ORDER BY coalesce(first_run_ordinal,0),provider_thread_id")
	if err != nil {
		return nil, "", err
	}
	s.work.items, err = s.read("OrchestrationV2TurnItemJson", `SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND type IN ('command_execution','dynamic_tool','subagent') AND status IN ('pending','running','waiting') ORDER BY ordinal,turn_item_id`)
	if err != nil {
		return nil, "", err
	}
	if expect := input["expectedLatestRunId"]; expect != nil && (len(s.runs) == 0 || s.runs[len(s.runs)-1]["id"] != expect) {
		return nil, "The thread received another run before settlement.", nil
	}
	for _, r := range s.runs {
		if r["status"] == "queued" {
			s.queued = append(s.queued, r)
		}
	}
	if len(s.queued) > 0 {
		msgs, err := s.read("OrchestrationV2ConversationMessageJson", "SELECT payload_json FROM orchestration_v2_projection_messages WHERE thread_id=? AND message_id IN (SELECT value FROM json_each(?))", jsonValue(cohortIDs(s.queued, "userMessageId")))
		if err != nil {
			return nil, "", err
		}
		for _, m := range msgs {
			s.messages[rawString(m, "id")] = m
		}
	}
	if reason := s.blocker(); reason != "" {
		return nil, "Thread " + c.thread + " " + reason, nil
	}
	for _, req := range s.requests {
		if req["status"] == "pending" {
			if err = s.cancelQuestion(req); err != nil {
				return nil, "", err
			}
		}
	}
	for _, r := range s.queued {
		if err = s.cancelQueued(r); err != nil {
			return nil, "", err
		}
	}
	sessions, err := s.read("OrchestrationV2ProviderSessionJson", boundSessionsSQL)
	if err != nil {
		return nil, "", err
	}
	ts := now()
	settledThread(t, input["settledAt"], ts)
	s.changes = append(s.changes, threadChange{"thread.settled", ts, t, changeMeta(nil, nil, t["providerInstanceId"], nil), t})
	if err = s.closePendingLinks(ts); err != nil {
		return nil, "", err
	}
	for _, session := range sessions {
		if session["status"] == "stopped" || session["status"] == "error" {
			continue
		}
		p := object{"providerSessionId": session["id"], "detachedAt": ts, "reason": "Thread settled."}
		s.add("provider-session.detached", ts, p, changeMeta(nil, nil, session["providerInstanceId"], session["driver"]))
	}
	return s.changes, "", nil
}

func (s *threadSettlement) closePendingLinks(ts string) error {
	links, err := s.read("OrchestrationV2TurnItemJson", "SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND type='link_request' AND status='waiting' ORDER BY ordinal,turn_item_id")
	if err != nil {
		return err
	}
	for _, link := range links {
		if link["linkStatus"] == "pending" {
			link["linkStatus"] = "cancelled"
			s.cancelItem(link, ts)
		}
	}
	return nil
}

func settledThread(t object, at any, ts string) {
	already := t["settledOverride"] == "settled" && t["settledAt"] != nil && t["pinnedAt"] == nil
	if !already {
		if at == nil {
			at = ts
		}
		t["settledAt"] = at
	}
	if !already || t["snoozedAt"] != nil || t["snoozedUntil"] != nil {
		t["updatedAt"] = ts
	}
	t["settledOverride"] = "settled"
	for _, key := range []string{"unsettledAt", "snoozedUntil", "snoozedAt", "pinnedAt", "pinOrderKey", "activeOrderKey", "activeOrderAt"} {
		t[key] = nil
	}
	if r := asObject(t["limitRecovery"]); r != nil {
		r["autoResume"], r["snooze"] = false, false
	}
	endPullRequestWatches(t)
}

func endPullRequestWatches(t object) {
	for _, v := range arrayField(t, "pullRequests") {
		pr := asObject(v)
		if watch := pr["watch"]; watch != nil {
			pr["endedWatch"] = watch
			delete(pr, "watch")
		}
	}
}

func (s *threadSettlement) blocker() string {
	for _, r := range s.requests {
		if r["status"] == "pending" && (r["kind"] != "user_input" || asObject(r["responseCapability"])["type"] != "message") {
			return "is waiting on an approval or question. Answer it before settling."
		}
	}
	rolled := map[any]bool{}
	var latest object
	for _, r := range s.runs {
		switch r["status"] {
		case "preparing", "starting", "running", "waiting":
			return "is still running. Stop it before settling."
		case "queued":
			continue
		case "rolled_back":
			rolled[r["id"]] = true
		}
		latest = r
	}
	for _, r := range s.queued {
		m := s.messages[rawString(r, "userMessageId")]
		if m["role"] != "user" || (m["createdBy"] == "user" && m["scheduledTaskId"] == nil && m["notification"] == nil && m["delegatedCompletion"] == nil) {
			return "has a queued message. Send it or remove it from the queue before settling."
		}
	}
	s.work.items = slices.DeleteFunc(s.work.items, func(item object) bool {
		return rolled[item["runId"]] || item["type"] == "subagent" && item["origin"] == "app_owned"
	})
	for _, task := range s.work.pending(object{"latestRunId": latest["id"], "status": latest["status"], "activeProviderThreadId": s.thread["activeProviderThreadId"]}) {
		if task["awaited"] == true || task["kind"] == "subagent" || task["kind"] == "background_task" {
			return "is still running background agents or commands, and settling would end them. Wait for them to finish, or press Stop, then settle."
		}
	}
	return ""
}

func (s *threadSettlement) add(kind, ts string, p, meta object) {
	s.changes = append(s.changes, threadChange{kind: kind, at: ts, payload: p, meta: meta})
}

func (s *threadSettlement) cancelItem(item object, ts string) {
	item["status"], item["completedAt"], item["updatedAt"] = "cancelled", ts, ts
	s.add("turn-item.updated", ts, item, changeMeta(item["runId"], item["nodeId"], nil, nil))
}

func (s *threadSettlement) node(id any) (object, error) {
	list, err := s.read("OrchestrationV2ExecutionNodeJson", "SELECT payload_json FROM orchestration_v2_projection_nodes WHERE thread_id=? AND node_id=?", id)
	if err != nil || len(list) == 0 {
		return nil, err
	}
	return list[0], nil
}

func (s *threadSettlement) cancelQuestion(r object) error {
	node, err := s.node(r["nodeId"])
	if err != nil {
		return err
	}
	items, err := s.read("OrchestrationV2TurnItemJson", `SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND node_id=? AND type IN ('approval_request','user_input_request') AND json_extract(payload_json,'$.requestId')=? ORDER BY ordinal LIMIT 1`, r["nodeId"], r["id"])
	if err != nil {
		return err
	}
	ts := now()
	r["status"], r["decision"], r["resolvedAt"] = "resolved", "cancel", ts
	meta := changeMeta(node["runId"], r["nodeId"], nil, nil)
	s.add("runtime-request.updated", ts, r, meta)
	if node != nil {
		node["status"], node["completedAt"] = "cancelled", ts
		s.add("node.updated", ts, node, meta)
	}
	for _, i := range items {
		s.cancelItem(i, ts)
	}
	return nil
}

func (s *threadSettlement) cancelQueued(r object) error {
	node, err := s.node(r["rootNodeId"])
	if err != nil {
		return err
	}
	var attempt object
	if node != nil {
		attempts, err := s.read("OrchestrationV2RunAttemptJson", "SELECT payload_json FROM orchestration_v2_projection_run_attempts WHERE thread_id=? AND attempt_id=?", r["activeAttemptId"])
		if err != nil {
			return err
		}
		if len(attempts) > 0 {
			attempt = attempts[0]
		}
	}
	msg := s.messages[rawString(r, "userMessageId")]
	var tasks []object
	if completion := asObject(msg["delegatedCompletion"]); completion != nil {
		tasks, err = s.read("OrchestrationV2SubagentJson", "SELECT payload_json FROM orchestration_v2_projection_subagents WHERE thread_id=? AND run_id=? AND origin='app_owned' ORDER BY started_at,subagent_id", completion["parentRunId"])
		if err != nil {
			return err
		}
	}
	s.cancelProjectedRun(r, msg, node, attempt, tasks, true)
	return nil
}
