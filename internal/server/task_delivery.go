package server

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
)

func (s *Server) acknowledgeTask(ctx context.Context, caller mcpCaller, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	tasks, err := storedObjects(tx, "OrchestrationV2SubagentJson", `SELECT payload_json FROM orchestration_v2_projection_subagents WHERE thread_id=? AND subagent_id=? AND origin='app_owned'`, caller.thread, id)
	if err != nil || len(tasks) == 0 {
		return err
	}
	var observer *string
	err = tx.QueryRow(`SELECT (SELECT run_id FROM orchestration_v2_projection_runs WHERE thread_id=? AND provider_instance_id=?
 AND status IN ('preparing','starting','running','waiting') ORDER BY ordinal DESC LIMIT 1)`, caller.thread, caller.provider).Scan(&observer)
	if err != nil {
		return err
	}
	parent, err := threadRow(tx, caller.thread)
	if err != nil {
		return err
	}
	d := threadSettlement{tx: tx, thread: parent}
	ts := now()
	if err := d.resolveTaskRead(tasks[0], observer, ts); err != nil {
		return err
	}
	c := sidebarCommand{thread: caller.thread, op: "delegated_task.completion-delivery.acknowledge", id: "command:mcp:" + caller.namespace + ":thread-read-acknowledge:" + uuid.NewString()}
	seq, err := threadSequence(tx, c.thread)
	if err != nil {
		return err
	}
	if _, err = c.commitChanges(tx, d.changes, ts, seq); err != nil {
		return err
	}
	if len(d.changes) > 0 {
		s.signalStream("shell", false)
		s.signalStream("thread/"+caller.thread, false)
	}
	return nil
}

func (s *threadSettlement) deliveryRecord(query string, key any) (object, error) {
	if key == nil {
		return nil, nil
	}
	rows, err := objects(s.tx, query, s.thread["id"], key)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return rows[0], nil
}

const deliveryRunSQL = "SELECT payload_json FROM orchestration_v2_projection_runs WHERE thread_id=? AND run_id=?"

func (s *threadSettlement) resolveTaskRead(task object, observer *string, ts string) error {
	parent, err := s.deliveryRecord(deliveryRunSQL, task["runId"])
	if err != nil {
		return err
	}
	state := asObject(task["completionDelivery"])["state"]
	meta := changeMeta(task["runId"], task["id"], task["providerInstanceId"], task["driver"])
	updateTask := func(state string) {
		task["completionDelivery"] = object{"state": state, "observedByRunId": observer}
		task["updatedAt"] = ts
		s.add("subagent.updated", ts, task, meta)
	}
	cohort := asObject(parent["delegatedCompletion"])
	delivery := asObject(cohort["delivery"])
	ids := arrayField(delivery, "taskIds")
	if observer != nil {
		if state == "acknowledged" || state == "disposed" {
			s.add("subagent.updated", ts, task, meta)
			return nil
		}
		updateTask("acknowledged")
		if !slices.Contains(ids, task["id"]) {
			return nil
		}
		ids = slices.DeleteFunc(ids, func(id any) bool { return id == task["id"] })
	} else {
		if state != "pending" || !terminalTaskOutcome(task["status"]) {
			return nil
		}
		switch parent["status"] {
		case "preparing", "starting", "running":
			return nil
		}
		if parent == nil || s.thread["deletedAt"] != nil || s.thread["archivedAt"] != nil || cohort != nil && cohort["disposition"] != "open" {
			updateTask("disposed")
			return nil
		}
		if delivery == nil {
			var ordinal int
			if err := s.tx.QueryRow("SELECT count(*)+1 FROM orchestration_v2_projection_messages WHERE thread_id=?", s.thread["id"]).Scan(&ordinal); err != nil {
				return err
			}
			generation := mcpInt(cohort, "nextGeneration", 1, 1<<52)
			message := fmt.Sprintf("message:thread:%s:ordinal:%d:%s", launchIDPart(rawString(s.thread, "id")), ordinal, uuid.NewString())
			if cohort == nil {
				cohort = object{}
			}
			delivery = object{"generation": generation, "messageId": message}
			cohort["disposition"], cohort["nextGeneration"], cohort["delivery"] = "open", generation+1, delivery
			parent["delegatedCompletion"] = cohort
		}
		if !slices.Contains(ids, task["id"]) {
			ids = append(ids, task["id"])
		}
	}
	msg, err := s.deliveryRecord("SELECT payload_json FROM orchestration_v2_projection_messages WHERE thread_id=? AND message_id=? AND role='user'", delivery["messageId"])
	if err != nil {
		return err
	}
	wake, err := s.deliveryRecord(deliveryRunSQL, msg["runId"])
	if err != nil {
		return err
	}
	if observer == nil {
		if wake != nil && (wake["status"] != "queued" || wake["userMessageId"] != delivery["messageId"]) {
			return nil
		}
		updateTask("claimed")
	}
	delivery["taskIds"] = ids
	if len(ids) == 0 && (wake == nil || wake["status"] == "queued") {
		cohort["delivery"] = nil
	}
	s.add("run.updated", ts, parent, changeMeta(parent["id"], parent["rootNodeId"], parent["providerInstanceId"], nil))
	if wake["status"] != "queued" {
		return nil
	}
	if len(ids) == 0 {
		node, err := s.node(wake["rootNodeId"])
		if err != nil {
			return err
		}
		attempt, err := s.deliveryRecord("SELECT payload_json FROM orchestration_v2_projection_run_attempts WHERE thread_id=? AND attempt_id=?", wake["activeAttemptId"])
		if err != nil {
			return err
		}
		s.cancelProjectedRunAt(wake, nil, node, attempt, nil, false, ts)
		return nil
	}
	tasks, err := objects(s.tx, `SELECT payload_json FROM orchestration_v2_projection_subagents WHERE thread_id=? AND subagent_id IN (SELECT value FROM json_each(?))`, s.thread["id"], jsonValue(ids))
	if err != nil {
		return err
	}
	msg["text"], msg["updatedAt"] = wakeDetail(ids, tasks), ts
	msg["delegatedCompletion"] = object{"parentRunId": parent["id"], "generation": delivery["generation"], "taskIds": ids}
	messageMeta := changeMeta(wake["id"], wake["rootNodeId"], wake["providerInstanceId"], nil)
	if observer == nil {
		messageMeta = changeMeta(msg["runId"], msg["nodeId"], parent["providerInstanceId"], nil)
	}
	s.add("message.updated", ts, msg, messageMeta)
	return nil
}

func wakeDetail(ids []any, tasks []object) string {
	lines := make([]string, 0, len(ids))
	remaining := 16000
	for _, id := range ids {
		t := recordWithField(tasks, "id", id)
		label := fmt.Sprintf("Delegated task %v", id)
		if t["title"] != nil {
			label += " (" + rawString(t, "title") + ")"
		}
		if t["childThreadId"] != nil {
			label += " in child thread " + rawString(t, "childThreadId")
		}
		if t != nil {
			label += " [" + rawString(t, "status") + "]"
		} else {
			label += " reached a terminal state"
		}
		detail := label + ":\n" + rawString(t, "result")
		if t["result"] != nil && len(detail) <= remaining {
			lines = append(lines, detail)
			remaining -= len(detail)
		} else {
			lines = append(lines, fmt.Sprintf("%s. Use task_status with taskId %v to read the result.", label, id))
		}
	}
	return strings.Join(lines, "\n\n")
}
