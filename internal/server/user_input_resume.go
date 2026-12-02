package server

import (
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"
)

func restoredQuestion(tx *sql.Tx, thread, id string, nodeID any) (item, node object, err error) {
	items, err := objects(tx, `SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND node_id=? AND type='user_input_request' AND json_extract(payload_json,'$.requestId')=? ORDER BY ordinal LIMIT 1`, thread, nodeID, id)
	if err != nil {
		return nil, nil, err
	}
	nodes, err := objects(tx, "SELECT payload_json FROM orchestration_v2_projection_nodes WHERE thread_id=? AND node_id=?", thread, nodeID)
	if len(items) != 0 {
		item = items[0]
	}
	if len(nodes) != 0 {
		node = nodes[0]
	}
	return item, node, err
}

func answerText(v any) string {
	if s, ok := v.(string); ok {
		return strings.Trim(s, jsWhitespace)
	}
	parts, _ := v.([]any)
	values := make([]string, 0, len(parts))
	for _, part := range parts {
		s, _ := part.(string)
		if strings.Trim(s, jsWhitespace) == "" {
			return ""
		}
		values = append(values, s)
	}
	return strings.Trim(strings.Join(values, ", "), jsWhitespace)
}

func restoredAnswerMessage(c sidebarCommand, id string, item, answers, files object) (object, string) {
	var replies []string
	attached := []any{}
	questions := providerRows(item["questions"])
	known := make(map[string]bool, len(questions))
	for _, q := range questions {
		key, prompt := rawString(q, "id"), rawString(q, "question")
		known[key] = true
		uploads := arrayField(files, key)
		attached = append(attached, uploads...)
		text := answerText(answers[key])
		if selected, ok := answers[key].([]any); ok && len(selected) == 0 && q["multiSelect"] == true && q["required"] != true {
			text = "None selected"
		}
		switch {
		case text != "":
			replies = append(replies, prompt+"\n"+text)
		case len(uploads) != 0:
			replies = append(replies, prompt)
		case q["required"] != false:
			return nil, "Answer each question before sending."
		}
	}
	for key, v := range answers {
		if !known[key] && answerText(v) == "" {
			return nil, "Answer each question before sending."
		}
	}
	if len(replies) == 0 {
		return nil, "Enter an answer before sending."
	}
	for _, key := range slices.Sorted(maps.Keys(files)) {
		if !known[key] {
			attached = append(attached, arrayField(files, key)...)
		}
	}
	return object{"type": "message.dispatch", "commandId": c.id, "threadId": c.thread, "messageId": "async-answer:" + id,
		"text": strings.Join(replies, "\n\n"), "attachments": attached, "createdBy": "user", "creationSource": "server",
		"dispatchMode": object{"type": "queue_after_active"}}, ""
}

func (s *Server) sendRestoredAnswer(tx *sql.Tx, c sidebarCommand, input object, changes []threadChange, ts string) (object, error) {
	var target string
	err := tx.QueryRow(`SELECT r.run_id FROM orchestration_v2_projection_runs r
 JOIN orchestration_v2_projection_provider_threads p ON p.provider_thread_id=r.provider_thread_id
 JOIN orchestration_v2_projection_provider_sessions s ON s.provider_session_id=p.provider_session_id
 JOIN orchestration_v2_projection_provider_turns t ON t.provider_thread_id=p.provider_thread_id AND t.run_attempt_id=json_extract(r.payload_json,'$.activeAttemptId') AND t.node_id=json_extract(r.payload_json,'$.rootNodeId')
 WHERE r.thread_id=? AND r.status='running' AND t.status='running' AND json_extract(s.payload_json,'$.capabilities.turns.supportsActiveSteering')=1 ORDER BY r.ordinal LIMIT 1`, c.thread).Scan(&target)
	if err == nil {
		input["dispatchMode"] = object{"type": "steer_active", "targetRunId": target}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	result, handled, err := s.enqueueMessage(tx, input, c, changes)
	if handled || err != nil {
		if err == nil {
			s.notify("thread/" + c.thread)
			s.notify("shell")
		}
		return result, err
	}

	t, seq, err := s.recordTurn(tx, input, nil, changes...)
	if err != nil {
		return nil, err
	}
	parent := followupParent(t.thread, input)
	if parent != "" {
		seq, err = t.recordParentFollowup(tx, input, parent, seq)
		if err != nil {
			return nil, err
		}
	}
	result, err = c.commitChanges(tx, nil, ts, seq)
	if err == nil {
		if parent != "" {
			s.signalStream("thread/"+parent, false)
		}
		s.startTurn(t, rawString(input, "text"), nil)
	}
	return result, err
}
