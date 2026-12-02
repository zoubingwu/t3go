package server

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

type claudeTextStream struct {
	tools        map[string]object
	model        string
	hasSubagents bool
	turn         *turn
	message      string
	next         int
	blocks       map[int]*assistantReply
	streamed     []string
	seen         bool
}

func (s *claudeTextStream) consume(frame object) error {
	if frame["type"] == "user" || frame["type"] == "assistant" {
		if err := s.toolBlocks(frame); err != nil {
			return err
		}
	}
	switch frame["type"] {
	case "stream_event":
		return s.event(asObject(frame["event"]))
	case "assistant":
		msg := asObject(frame["message"])
		if id := rawString(frame, "uuid"); id != "" {
			asObject(s.turn.providerTurn["nativeTurnRef"])["nativeId"] = id
		}
		if model := rawString(msg, "model"); model != "" && model != "<synthetic>" {
			s.model = model
		}
		var text []string
		for _, v := range arrayField(msg, "content") {
			block := asObject(v)
			if block["type"] == "text" {
				text = append(text, rawString(block, "text"))
			}
		}
		all := strings.Join(text, "")
		if rawString(msg, "id") == s.message {
			all = strings.TrimPrefix(all, strings.Join(s.streamed, ""))
		}
		return s.snapshot(rawString(frame, "uuid"), all)
	}
	return nil
}

func (s *claudeTextStream) result(f object) error {
	if f["is_error"] == true || f["subtype"] != "success" {
		return claudeGuideFailure(jsonValue(f), "", 1)
	}
	usage := asObject(f["usage"])
	if in, ok := usage["input_tokens"].(float64); ok {
		if out, ok := usage["output_tokens"].(float64); ok {
			totals := object{"usageScope": "main_agent", "hasSubagents": s.hasSubagents, "usageStatus": "complete", "inputTokens": in + queueNumber(usage, "cache_read_input_tokens") + queueNumber(usage, "cache_creation_input_tokens"), "outputTokens": out}
			if s.model != "" {
				totals["models"] = []string{s.model}
			}
			s.turn.providerTurn["turnTokenUsage"] = totals
		}
	}
	if !s.seen && strings.TrimSpace(rawString(f, "result")) != "" {
		if err := s.snapshot(rawString(f, "uuid"), rawString(f, "result")); err != nil {
			return err
		}
	}
	return nil
}

func (s *claudeTextStream) snapshot(id, text string) error {
	if text == "" {
		return nil
	}
	s.seen = true
	return s.turn.flushReply(&assistantReply{native: id, text: text}, true)
}

func (s *claudeTextStream) event(event object) error {
	index := int(queueNumber(event, "index"))
	switch event["type"] {
	case "message_start":
		s.message = rawString(asObject(event["message"]), "id")
		s.blocks = make(map[int]*assistantReply)
		s.streamed = nil
		s.next = 0
	case "content_block_start":
		block := asObject(event["content_block"])
		if block["type"] != "text" || s.message == "" {
			return nil
		}
		r := &assistantReply{native: fmt.Sprintf("%s:text:%d", s.message, s.next)}
		s.next++
		s.blocks[index] = r
		s.turn.replies = append(s.turn.replies, r)
		return s.append(r, rawString(block, "text"))
	case "content_block_delta":
		delta := asObject(event["delta"])
		if r := s.blocks[index]; r != nil && delta["type"] == "text_delta" {
			return s.append(r, rawString(delta, "text"))
		}
	case "content_block_stop":
		if r := s.blocks[index]; r != nil {
			delete(s.blocks, index)
			s.streamed = append(s.streamed, r.text)
			if r.text != "" {
				return s.turn.flushReply(r, true)
			}
		}
	}
	return nil
}

func (s *claudeTextStream) append(r *assistantReply, text string) error {
	if text == "" {
		return nil
	}
	r.text += text
	s.seen = true
	if time.Since(r.lastFlush) < 200*time.Millisecond {
		return nil
	}
	return s.turn.flushReply(r, false)
}

func (t *turn) claudeControl(ctx context.Context, wire *json.Encoder, frame object) error {
	request := asObject(frame["request"])
	id := rawString(frame, "request_id")
	send := func(result object) error {
		return wire.Encode(object{"type": "control_response", "response": object{"subtype": "success", "request_id": id, "response": result}})
	}
	if request["subtype"] != "can_use_tool" {
		return wire.Encode(object{"type": "control_response", "response": object{"subtype": "error", "request_id": id, "error": "Unsupported Claude control request"}})
	}
	tool := rawString(request, "tool_name")
	input := asObject(request["input"])
	kind := "command"
	prompt := tool
	switch tool {
	case "Bash":
		prompt = rawString(input, "command")
	case "Edit", "Write", "MultiEdit", "NotebookEdit":
		kind = "file-change"
		prompt = tool + ": " + cmp.Or(str(input, "file_path"), str(input, "notebook_path"), str(input, "path"))
	case "Read", "Glob", "Grep", "LS":
		kind = "file-read"
		prompt = tool + ": " + cmp.Or(str(input, "file_path"), str(input, "notebook_path"), str(input, "path"))
	}
	native := cmp.Or(rawString(request, "tool_use_id"), id)
	ref := object{"driver": t.driver, "nativeId": native, "strength": "strong"}
	stamp := now()
	requestID := "runtime-request:provider:" + t.driver + ":provider-turn:" + launchIDPart(rawString(t.providerTurn, "id")) + ":native-request:" + launchIDPart(native) + ":" + uuid.NewString()
	node := "node:runtime-request:" + launchIDPart(requestID)
	req := object{"id": requestID, "nodeId": node, "providerTurnId": t.providerTurn["id"], "nativeRequestRef": ref, "kind": kind, "status": "pending", "createdAt": stamp, "resolvedAt": nil, "responseCapability": object{"type": "live", "providerSessionId": t.providerSessionID, "supportsFeedback": true}}
	item := object{"id": "turn-item:runtime-request:" + launchIDPart(requestID), "threadId": t.thread["id"], "runId": t.run["id"], "nodeId": node, "providerThreadId": t.run["providerThreadId"], "providerTurnId": t.providerTurn["id"], "nativeItemRef": ref, "parentItemId": nil, "status": "waiting", "type": "approval_request", "title": nil, "startedAt": stamp, "completedAt": nil, "updatedAt": stamp, "requestId": requestID, "requestKind": kind, "prompt": prompt}
	approvalNode := object{
		"id": node, "threadId": t.thread["id"], "runId": t.run["id"], "rootNodeId": t.run["rootNodeId"],
		"parentNodeId": "node:provider:" + t.driver + ":native-item:" + launchIDPart(native),
		"kind":         "approval_request", "countsForRun": false, "providerThreadId": t.run["providerThreadId"],
		"providerTurnId": t.providerTurn["id"], "nativeItemRef": ref, "runtimeRequestId": requestID,
		"checkpointScopeId": nil, "startedAt": stamp,
	}
	return t.awaitApproval(ctx, req, item, approvalNode, func(decision, feedback string) error {
		if decision == "accept" || decision == "acceptForSession" {
			result := object{"behavior": "allow", "updatedInput": input, "toolUseID": native, "decisionClassification": "user_temporary"}
			if decision == "acceptForSession" {
				result["decisionClassification"] = "user_permanent"
				var updates []object
				for _, v := range arrayField(request, "permission_suggestions") {
					u := asObject(v)
					if u == nil || (u["type"] == "setMode" && t.s.policy.modeCeiling() != "") {
						continue
					}
					u["destination"] = "session"
					updates = append(updates, u)
				}
				if len(updates) == 0 {
					updates = []object{{"type": "addRules", "rules": []object{{"toolName": tool}}, "behavior": "allow", "destination": "session"}}
				}
				result["updatedPermissions"] = updates
			}
			return send(result)
		}
		result := object{"behavior": "deny", "toolUseID": native, "decisionClassification": "user_reject", "message": "User declined tool execution."}
		if decision == "cancel" {
			result["interrupt"] = true
			result["message"] = "User cancelled tool execution."
		}
		if strings.TrimSpace(feedback) != "" {
			result["message"] = "The user declined this tool call and said:\n" + strings.TrimSpace(feedback)
		}
		return send(result)
	})
}
