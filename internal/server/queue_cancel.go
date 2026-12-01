package server

import (
	"database/sql"
	"maps"
	"slices"
)

func (c sidebarCommand) cancelQueue(tx *sql.Tx, thread, input object) ([]threadChange, string, error) {
	s := threadSettlement{tx: tx, thread: thread}
	var err error
	s.runs, err = s.read("OrchestrationV2RunJson", "SELECT payload_json FROM orchestration_v2_projection_runs WHERE thread_id=? ORDER BY ordinal")
	if err != nil {
		return nil, "", err
	}
	msgs, err := s.read("OrchestrationV2ConversationMessageJson", "SELECT payload_json FROM orchestration_v2_projection_messages WHERE thread_id=? AND run_id=? AND role='user' ORDER BY created_at,message_id", input["runId"])
	if err != nil {
		return nil, "", err
	}
	attempts, err := s.read("OrchestrationV2RunAttemptJson", "SELECT payload_json FROM orchestration_v2_projection_run_attempts WHERE thread_id=? ORDER BY run_id,attempt_ordinal")
	if err != nil {
		return nil, "", err
	}
	nodes, err := s.read("OrchestrationV2ExecutionNodeJson", `SELECT payload_json FROM orchestration_v2_projection_nodes WHERE rowid IN (
 SELECT rowid FROM orchestration_v2_projection_nodes WHERE thread_id=?1 AND
 (kind IN ('tool_call','assistant_message','reasoning') AND status IN ('completed','interrupted','failed','cancelled','rolled_back') AND run_id IS NOT NULL)=0
 UNION ALL SELECT rowid FROM orchestration_v2_projection_nodes WHERE thread_id=?1 AND run_id IN
 (SELECT run_id FROM orchestration_v2_projection_runs WHERE thread_id=?1 AND status IN `+liveRunSQL+`) AND kind IN ('tool_call','assistant_message','reasoning')
 AND status IN ('completed','interrupted','failed','cancelled','rolled_back')) ORDER BY coalesce(started_at,''),node_id`)
	if err != nil {
		return nil, "", err
	}
	tasks, err := s.read("OrchestrationV2SubagentJson", "SELECT payload_json FROM orchestration_v2_projection_subagents WHERE thread_id=? ORDER BY coalesce(started_at,''),subagent_id")
	if err != nil {
		return nil, "", err
	}
	run := recordWithField(s.runs, "id", input["runId"])
	if run["status"] != "queued" {
		return nil, "Run " + rawString(input, "runId") + " is not queued.", nil
	}
	s.cancelProjectedRun(run, recordWithField(msgs, "id", run["userMessageId"]), recordWithField(nodes, "id", run["rootNodeId"]), recordWithField(attempts, "id", run["activeAttemptId"]), tasks, false)
	return s.changes, "", nil
}

func (s *threadSettlement) cancelProjectedRun(r, m, node, attempt object, tasks []object, settling bool) {
	s.cancelProjectedRunAt(r, m, node, attempt, tasks, settling, now())
}

func (s *threadSettlement) cancelProjectedRunAt(r, m, node, attempt object, tasks []object, settling bool, ts string) {
	if completion := asObject(m["delegatedCompletion"]); completion != nil {
		if parent := recordWithField(s.runs, "id", completion["parentRunId"]); parent != nil {
			var wake []any
			if !settling {
				wake = append([]any{}, arrayField(completion, "taskIds")...)
			}
			s.disposeCompletion(parent, tasks, wake, ts, "disposed")
		}
	}
	p := maps.Clone(r)
	p["status"], p["completedAt"], p["queuePosition"] = "cancelled", ts, nil
	meta := changeMeta(r["id"], r["rootNodeId"], r["providerInstanceId"], nil)
	s.add("run.updated", ts, p, meta)
	if node != nil {
		if attempt != nil {
			attempt["status"], attempt["completedAt"] = "cancelled", ts
			s.add("run-attempt.updated", ts, attempt, meta)
		}
		node["status"], node["completedAt"] = "cancelled", ts
		s.add("node.updated", ts, node, meta)
	}
	guest := asObject(asObject(m["context"])["guest"])
	share := asObject(s.thread["guestShare"])
	if guest != nil && share["id"] == guest["shareId"] {
		messages := slices.Clone(arrayField(share, "messages"))
		for i, v := range messages {
			msg := asObject(v)
			if msg["id"] == guest["guestMessageId"] && msg["status"] == "sent" {
				msg = maps.Clone(msg)
				msg["status"] = "dismissed"
				messages[i] = msg
				nextShare := maps.Clone(share)
				nextShare["messages"] = messages
				t := maps.Clone(s.thread)
				t["guestShare"], t["updatedAt"] = nextShare, ts
				s.changes = append(s.changes, threadChange{"thread.guest-share-updated", ts, t, changeMeta(nil, nil, t["providerInstanceId"], nil), t})
				break
			}
		}
	}
}

func (s *threadSettlement) disposeCompletion(parent object, all []object, wake []any, ts, disposition string) {
	cohort := asObject(parent["delegatedCompletion"])
	var pending []object
	count := 0
	keepOpen := false
	for _, task := range all {
		if task["origin"] != "app_owned" || task["runId"] != parent["id"] {
			continue
		}
		count++
		switch asObject(task["completionDelivery"])["state"] {
		case "acknowledged", "delivered", "disposed":
			continue
		}
		if wake != nil && cohort["disposition"] == "open" && !slices.Contains(wake, task["id"]) {
			keepOpen = true
			continue
		}
		pending = append(pending, task)
	}
	if cohort == nil && count == 0 {
		return
	}
	p := maps.Clone(parent)
	if !keepOpen {
		next := cohort["nextGeneration"]
		if next == nil {
			next = 1
		}
		if cohort["disposition"] == "disposed" {
			disposition = "disposed"
		}
		p["delegatedCompletion"] = object{"disposition": disposition, "nextGeneration": next, "delivery": nil}
	}
	s.add("run.updated", ts, p, changeMeta(parent["id"], parent["rootNodeId"], parent["providerInstanceId"], nil))
	for _, task := range pending {
		task["completionDelivery"] = object{"state": "disposed", "observedByRunId": nil}
		task["updatedAt"] = ts
		s.add("subagent.updated", ts, task, changeMeta(task["runId"], task["id"], task["providerInstanceId"], task["driver"]))
	}
}
