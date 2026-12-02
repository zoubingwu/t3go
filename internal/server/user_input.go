package server

import (
	"cmp"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"strings"

	"t3go/internal/codex"
)

type liveQuestion struct {
	request, item, node object
	instance            string
	deliver             func(object) error
}

func questionText(v object, key, fallback string) string {
	return cmp.Or(strings.Trim(rawString(v, key), jsWhitespace), fallback)
}

func (t *turn) openCodexQuestion(client *codex.Client, f codex.Frame) (string, error) {
	native := rawString(f.Params, "itemId")
	req, item, node := t.providerApprovalRecords(native, "strong", "user_input", "", t.run["rootNodeId"])
	nodeID := "node:provider:codex:native-item:" + launchIDPart(native)
	req["nodeId"] = nodeID
	node["id"], node["kind"], node["status"], node["completedAt"] = nodeID, "user_input_request", "waiting", nil
	item["nodeId"], item["id"], item["type"] = nodeID, t.toolItemID(native), "user_input_request"
	delete(item, "requestKind")
	delete(item, "prompt")
	nativeIDs := map[string]string{}
	questions := []object{}
	for i, val := range arrayField(f.Params, "questions") {
		q := asObject(val)
		id := questionText(q, "id", fmt.Sprintf("question-%d", i+1))
		nativeIDs[id] = rawString(q, "id")
		options := []object{}
		for j, val := range arrayField(q, "options") {
			o := asObject(val)
			options = append(options, object{"label": questionText(o, "label", fmt.Sprintf("Option %d", j+1)), "description": questionText(o, "description", rawString(o, "label"))})
		}
		questions = append(questions, object{"id": id, "header": questionText(q, "header", "Question"), "question": questionText(q, "question", "Choose an answer."), "options": options})
	}
	item["questions"] = questions
	live := &liveQuestion{instance: rawString(t.run, "providerInstanceId"), request: req, item: item, node: node, deliver: func(answers object) error {
		wire := object{}
		for id, v := range answers {
			if nativeID, ok := nativeIDs[id]; ok {
				values := v
				if text, ok := v.(string); ok {
					values = []string{text}
				}
				wire[nativeID] = object{"answers": values}
			}
		}
		return client.Reply(f, object{"answers": wire})
	}}
	tx, err := t.s.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if err = t.checkStart(tx); err != nil {
		return "", err
	}
	ts := rawString(req, "createdAt")
	meta := changeMeta(t.id, nodeID, t.run["providerInstanceId"], t.driver)
	thread := rawString(t.thread, "id")
	for _, change := range []threadChange{{"node.updated", ts, node, meta, nil}, {"turn-item.updated", ts, item, meta, nil}, {"runtime-request.updated", ts, req, meta, nil}} {
		if err = storeSystemThreadChange(tx, thread, change); err != nil {
			return "", err
		}
	}
	id := rawString(req, "id")
	t.s.questions.Store(id, live)
	if err = tx.Commit(); err != nil {
		t.s.questions.Delete(id)
		return "", err
	}
	t.changed()
	return id, nil
}

func questionAnswers(input object) (object, error) {
	if input == nil {
		return nil, nil
	}
	result := make(object, len(input))
	for key, v := range input {
		if wrapped := asObject(v); wrapped != nil {
			v = wrapped["answers"]
		}
		switch value := v.(type) {
		case string:
		case []any:
			for _, entry := range value {
				if _, ok := entry.(string); !ok {
					return nil, errors.New("Question answers must contain text.")
				}
			}
		default:
			return nil, errors.New("Question answers must contain text.")
		}
		result[key] = v
	}
	return result, nil
}

func (s *Server) respondToQuestion(cmd object, q *liveQuestion, limits *queueCaller) (object, error) {
	c := sidebarCommand{thread: rawString(cmd, "threadId"), id: rawString(cmd, "commandId"), op: "runtime-request.respond", mcp: limits}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if replay, err := c.replay(tx); err != nil || replay != nil {
		return replay, err
	}
	id, ts := rawString(cmd, "requestId"), now()
	reject := func(reason string) (object, error) {
		seq, err := threadSequence(tx, c.thread)
		if err != nil {
			return nil, err
		}
		return c.reject(tx, ts, seq, c.dispatchCause(reason), reason)
	}
	var status string
	err = tx.QueryRow("SELECT status FROM orchestration_v2_projection_runtime_requests WHERE thread_id=? AND runtime_request_id=?", c.thread, id).Scan(&status)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return reject("Runtime request " + id + " was not found.")
	case err != nil:
		return nil, err
	case status != "pending":
		return reject("Runtime request " + id + " is " + status + ".")
	case q == nil || q.item["threadId"] != c.thread:
		return reject("The provider is no longer waiting for this answer.")
	case cmd["feedback"] != nil:
		return reject("Feedback requires a live approval that supports it and a decline decision.")
	}
	answers, err := questionAnswers(asObject(cmd["answers"]))
	if err != nil {
		return reject(err.Error())
	}
	req, item, node := maps.Clone(q.request), maps.Clone(q.item), maps.Clone(q.node)
	state := "completed"
	if d := cmd["decision"]; d != nil {
		req["decision"] = d
		if d == "cancel" || d == "decline" {
			state = "cancelled"
		}
	}
	req["status"], req["resolvedAt"] = "resolved", ts
	node["status"], node["completedAt"] = state, ts
	item["status"], item["completedAt"], item["updatedAt"] = state, ts, ts
	if answers != nil {
		req["answers"] = answers
		texts := object{}
		for _, question := range providerRows(item["questions"]) {
			texts[rawString(question, "id")] = question["question"]
		}
		files := asObject(cmd["attachmentsByQuestionId"])
		if files == nil {
			files = object{}
		}
		item["questionAnswer"] = object{"requestId": id, "answers": answers, "attachmentsByQuestionId": files, "questionTextById": texts}
	}
	meta := changeMeta(node["runId"], node["id"], q.instance, "codex")
	changes := []threadChange{{"runtime-request.updated", ts, req, meta, nil}, {"node.updated", ts, node, meta, nil}, {"turn-item.updated", ts, item, meta, nil}}
	thread, err := threadRow(tx, c.thread)
	if err != nil {
		return nil, err
	}
	if limits != nil {
		if err = limits.permit(thread, true); err != nil {
			return nil, err
		}
		attempts, err := objects(tx, `SELECT a.payload_json FROM orchestration_v2_projection_run_attempts a JOIN orchestration_v2_projection_runs r ON a.attempt_id=json_extract(r.payload_json,'$.activeAttemptId') WHERE r.thread_id=? AND r.run_id=?`, c.thread, node["runId"])
		if err != nil {
			return nil, err
		}
		var attempt object
		if len(attempts) > 0 {
			attempt = attempts[0]
		}
		if err = c.permitSteeredAttempt(thread, attempt); err != nil {
			return nil, err
		}
	}
	if state == "completed" && thread["snoozedUntil"] != nil {
		thread["snoozedUntil"], thread["snoozedAt"], thread["updatedAt"] = nil, nil, ts
		changes = append(changes, threadChange{"thread.unsnoozed", ts, thread, changeMeta(nil, nil, thread["providerInstanceId"], nil), thread})
	}
	effect := "effect:" + c.id + ":" + c.op + ":" + id
	delivery := object{"type": c.op, "requestId": id, "providerSessionId": asObject(req["responseCapability"])["providerSessionId"]}
	if answers != nil {
		delivery["answers"] = answers
	}
	if cmd["decision"] != nil {
		delivery["decision"] = cmd["decision"]
	}
	if err = insertLocalEffect(tx, c, c.op, delivery, effect, ts); err != nil {
		return nil, err
	}
	result, err := c.commitChanges(tx, changes, ts, 0)
	if err != nil {
		return nil, err
	}
	err = s.finishQuestionDelivery(c.thread, effect, id, q, q.deliver(answers))
	s.notify("thread/" + c.thread)
	s.notify("shell")
	return result, err
}

// A pipe error cannot tell whether the agent read its answer. Record the outcome once.
func (s *Server) finishQuestionDelivery(thread, effect, id string, q *liveQuestion, problem error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ts, status := now(), "succeeded"
	var detail any
	if problem != nil {
		status, detail = "failed", problem.Error()
		node := q.node
		item := object{"id": "turn-item:runtime-request-delivery-failure:" + id, "threadId": thread, "runId": node["runId"], "nodeId": node["id"],
			"providerThreadId": node["providerThreadId"], "providerTurnId": node["providerTurnId"], "nativeItemRef": nil, "parentItemId": nil,
			"status": "failed", "title": "Answer delivery not confirmed", "startedAt": ts, "completedAt": ts, "updatedAt": ts, "type": "error",
			"failure": object{"class": "transport_error", "message": "T3 Code could not confirm that your answer reached the agent. If the run stays stuck, stop it and try again.", "code": nil, "retryable": nil}}
		if err = storeSystemThreadChange(tx, thread, threadChange{"turn-item.updated", ts, item, changeMeta(node["runId"], node["id"], q.instance, nil), nil}); err != nil {
			return err
		}
	}
	if _, err = tx.Exec("UPDATE orchestration_v2_effect_outbox SET status=?,attempt_count=1,completed_at=?,updated_at=?,last_error=? WHERE effect_id=? AND status='pending'", status, ts, ts, detail, effect); err != nil {
		return err
	}
	return tx.Commit()
}
