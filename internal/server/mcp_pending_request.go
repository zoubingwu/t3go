package server

import (
	"cmp"
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
)

//go:embed mcp_pending_request_tool.json
var mcpPendingRequestSchema []byte

func (s *Server) mcpPendingRequest(ctx context.Context, caller mcpCaller, args object) object {
	action := rawString(args, "action")
	_, limits, refusal := s.mcpLinkCaller(ctx, caller, action == "respond")
	if refusal != nil {
		return mcpQueueError(refusal)
	}
	thread := cmp.Or(rawString(args, "threadId"), caller.thread)
	if _, failure := s.mcpThreadTarget(caller, limits, thread, action == "respond"); failure != nil {
		return failure
	}
	if action == "list" {
		var ids string
		err := s.exportReaders.QueryRowContext(ctx, `SELECT json_group_array(runtime_request_id ORDER BY created_at,runtime_request_id)
 FROM orchestration_v2_projection_runtime_requests WHERE thread_id=? AND kind='user_input' AND status='pending'`, thread).Scan(&ids)
		if err != nil {
			return mcpQueueError(err)
		}
		return mcpToolResult(jsJSON(object{"requestIds": json.RawMessage(ids)}))
	}
	id := rawString(args, "requestId")
	if id == "" {
		return mcpToolFailure("invalid_request", "This action needs `requestId`.")
	}
	if action == "respond" && args["answers"] == nil {
		return mcpToolFailure("invalid_request", "This action needs `answers`.")
	}
	var status string
	var questions []byte
	err := s.exportReaders.QueryRowContext(ctx, `SELECT r.status,json_extract(i.payload_json,'$.questions')
 FROM orchestration_v2_projection_runtime_requests r JOIN orchestration_v2_projection_turn_items i
 ON i.thread_id=r.thread_id AND i.node_id=r.node_id AND i.type='user_input_request' AND json_extract(i.payload_json,'$.requestId')=r.runtime_request_id
 WHERE r.thread_id=? AND r.runtime_request_id=? AND r.kind='user_input' ORDER BY i.ordinal LIMIT 1`, thread, id).Scan(&status, &questions)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return mcpToolFailure("invalid_request", "The pending user-input request was not found.")
	case err != nil:
		return mcpQueueError(err)
	case status == "resolved":
		return mcpToolFailure("invalid_request", "The user-input request was already answered.")
	case status != "pending":
		return mcpToolFailure("invalid_request", fmt.Sprintf("The user-input request is no longer pending (%s).", status))
	}
	if action == "read" {
		var decoded []object
		if err = json.Unmarshal(questions, &decoded); err != nil {
			return mcpQueueError(err)
		}
		items := make([]json.RawMessage, 0, len(decoded))
		for _, q := range decoded {
			options := arrayField(q, "options")
			ordered := make([]json.RawMessage, 0, len(options))
			for _, v := range options {
				ordered = append(ordered, json.RawMessage(orderedIdentityJSON(asObject(v), "label", "description", "value", "preview")))
			}
			q["options"] = ordered
			items = append(items, json.RawMessage(orderedIdentityJSON(q, "id", "header", "question", "options", "multiSelect", "allowCustomAnswer", "initialAnswer", "required")))
		}
		return mcpToolResult(orderedIdentityJSON(object{"requestId": id, "questions": items}, "requestId", "questions"))
	}
	q, _ := s.questions.Load(id)
	live, _ := q.(*liveQuestion)
	cmd := object{"commandId": "mcp:" + uuid.NewString(), "threadId": thread, "requestId": id, "answers": args["answers"]}
	result, err := s.respondToQuestion(cmd, live, &limits)
	if err != nil {
		return mcpQueueError(mcpThreadDispatchError(err))
	}
	return mcpToolResult(orderedIdentityJSON(result, "sequence"))
}
