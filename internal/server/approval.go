package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"t3go/internal/codex"
)

type approvalAnswer struct {
	decision, cmd, feedback string
	done                    chan error
}
type approval struct {
	choices []object
	thread  string
	answers chan approvalAnswer
	closed  chan struct{}
}

func (s *Server) answer(cmd object) (object, error) {
	id, thread, decision, command := str(cmd, "requestId"), str(cmd, "threadId"), str(cmd, "decision"), str(cmd, "commandId")
	if q, ok := s.questions.Load(id); ok || cmd["answers"] != nil {
		live, _ := q.(*liveQuestion)
		return s.respondToQuestion(cmd, live, nil)
	}
	if command == "" {
		return nil, errors.New("unsupported approval decision")
	}
	s.mu.Lock()
	a := s.approvals[id]
	s.mu.Unlock()
	if a == nil {
		var question bool
		err := s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_runtime_requests WHERE thread_id=? AND runtime_request_id=? AND kind='user_input')", thread, id).Scan(&question)
		if err != nil {
			return nil, err
		}
		if question {
			return s.respondToQuestion(cmd, nil, nil)
		}
	}
	if a == nil || a.thread != thread {
		return nil, errors.New("approval is no longer pending")
	}
	if a.choices != nil {
		if !slices.ContainsFunc(a.choices, func(option object) bool { return option["decision"] == decision }) {
			return nil, errors.New("unsupported MCP approval decision")
		}
	} else if !slices.Contains([]string{"accept", "acceptForSession", "decline", "cancel"}, decision) {
		return nil, errors.New("unsupported approval decision")
	}
	reply := approvalAnswer{decision: decision, cmd: command, feedback: rawString(cmd, "feedback"), done: make(chan error, 1)}
	select {
	case a.answers <- reply:
	case <-a.closed:
		return nil, errors.New("approval is no longer pending")
	}
	if e := <-reply.done; e != nil {
		return nil, e
	}
	seq, e := threadSequence(s.db, thread)
	return object{"sequence": seq}, e
}
func (t *turn) approval(ctx context.Context, client *codex.Client, f codex.Frame) error {
	thread := str(t.thread, "id")
	elicit := f.Method == "mcpServer/elicitation/request"
	kind := "command"
	if f.Method == "item/fileChange/requestApproval" {
		kind = "file-change"
	} else if elicit {
		kind = "mcp-elicitation"
	} else if f.Method != "item/commandExecution/requestApproval" {
		return fmt.Errorf("unsupported Codex approval %q", f.Method)
	}
	id, node, itemID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	ts := now()
	req := object{"id": id, "nodeId": node, "providerTurnId": nil, "nativeRequestRef": object{"driver": "codex", "nativeId": string(f.ID), "strength": "strong"}, "kind": kind, "status": "pending", "createdAt": ts, "resolvedAt": nil, "responseCapability": object{"type": "live", "providerSessionId": t.run["id"]}}
	item := object{"id": itemID, "threadId": thread, "runId": t.run["id"], "nodeId": node, "providerThreadId": t.run["providerThreadId"], "providerTurnId": nil, "nativeItemRef": nil, "parentItemId": nil, "status": "waiting", "type": "approval_request", "title": nil, "startedAt": ts, "completedAt": nil, "updatedAt": ts, "requestId": id, "requestKind": kind}
	if reason := str(f.Params, "reason"); reason != "" {
		item["reason"] = reason
	}
	if cmd := str(f.Params, "command"); cmd != "" {
		item["prompt"] = cmd
	}
	if !elicit {
		return t.awaitApproval(ctx, req, item, nil, func(decision, _ string) error {
			return client.Reply(f, object{"decision": decision})
		})
	}
	options, replies := elicitationChoices(f.Params)
	if replies["accept"] == nil {
		return client.Reply(f, object{"action": "cancel"})
	}
	name, message := rawString(f.Params, "serverName"), rawString(f.Params, "message")
	var hook pushHookApproval
	var isHook bool
	if name == "t3-code" || name == "t3-code-direct" {
		hook, isHook = t.s.mcpThreads.findHook(thread, message)
	}
	if isHook {
		item["pushHooks"] = hook.hooks
	} else if t.thread["runtimeMode"] == "full-access" {
		return client.Reply(f, replies["accept"])
	} else {
		item["appName"] = elicitationApp(f.Params)
	}
	ref := object{"driver": "codex", "nativeId": "mcp-elicitation:" + name, "strength": "strong"}
	req["nativeRequestRef"], item["nativeItemRef"] = ref, ref
	item["prompt"], item["options"] = message, options
	return t.awaitApproval(ctx, req, item, nil, func(decision, _ string) error {
		response := replies[decision]
		if isHook {
			t.s.mcpThreads.decideHook(thread, message, response["action"] == "accept")
		}
		return client.Reply(f, response)
	})
}

func (t *turn) providerApprovalRecords(native, strength, kind, prompt string, parent any) (object, object, object) {
	ref := object{"driver": t.driver, "nativeId": native, "strength": strength}
	stamp := now()
	requestID := "runtime-request:provider:" + t.driver + ":provider-turn:" + launchIDPart(rawString(t.providerTurn, "id")) + ":native-request:" + launchIDPart(native) + ":" + uuid.NewString()
	node := "node:runtime-request:" + launchIDPart(requestID)
	req := object{"id": requestID, "nodeId": node, "providerTurnId": t.providerTurn["id"], "nativeRequestRef": ref, "kind": kind, "status": "pending", "createdAt": stamp, "resolvedAt": nil, "responseCapability": object{"type": "live", "providerSessionId": t.providerSessionID}}
	item := object{"id": "turn-item:runtime-request:" + launchIDPart(requestID), "threadId": t.thread["id"], "runId": t.run["id"], "nodeId": node, "providerThreadId": t.run["providerThreadId"], "providerTurnId": t.providerTurn["id"], "nativeItemRef": ref, "parentItemId": nil, "status": "waiting", "type": "approval_request", "title": nil, "startedAt": stamp, "completedAt": nil, "updatedAt": stamp, "requestId": requestID, "requestKind": kind, "prompt": prompt}
	approvalNode := object{
		"id": node, "threadId": t.thread["id"], "runId": t.run["id"], "rootNodeId": t.run["rootNodeId"],
		"parentNodeId": parent,
		"kind":         "approval_request", "countsForRun": false, "providerThreadId": t.run["providerThreadId"],
		"providerTurnId": t.providerTurn["id"], "nativeItemRef": ref, "runtimeRequestId": requestID,
		"checkpointScopeId": nil, "startedAt": stamp,
	}
	return req, item, approvalNode
}

func (t *turn) awaitApproval(ctx context.Context, req, item, approvalNode object, reply func(string, string) error) error {
	thread, id := rawString(t.thread, "id"), rawString(req, "id")
	kind, node, ts := req["kind"], req["nodeId"], req["createdAt"]
	a := &approval{thread: thread, answers: make(chan approvalAnswer), closed: make(chan struct{})}
	if kind == "mcp-elicitation" {
		a.choices, _ = item["options"].([]object)
	}
	t.s.mu.Lock()
	t.s.approvals[id] = a
	t.s.mu.Unlock()
	defer func() { t.s.mu.Lock(); delete(t.s.approvals, id); close(a.closed); t.s.mu.Unlock() }()
	write := func(tx *sql.Tx, state, command string) error {
		req["status"] = state
		if approvalNode != nil {
			approvalNode["status"], approvalNode["completedAt"] = item["status"], item["completedAt"]
			if err := storeNode(tx, approvalNode); err != nil {
				return err
			}
			if _, err := event(tx, thread, command, "node.updated", approvalNode, t.run["providerInstanceId"]); err != nil {
				return err
			}
		}
		_, e := tx.Exec(`INSERT INTO orchestration_v2_projection_runtime_requests(runtime_request_id,thread_id,node_id,kind,status,created_at,resolved_at,payload_json) VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(runtime_request_id) DO UPDATE SET status=excluded.status,resolved_at=excluded.resolved_at,payload_json=excluded.payload_json`, id, thread, node, kind, state, ts, req["resolvedAt"], jsonValue(req))
		if e != nil {
			return e
		}
		if _, e = event(tx, thread, command, "runtime-request.updated", req, t.run["providerInstanceId"]); e != nil {
			return e
		}
		_, e = putTurnItem(tx, command, item, t.run["providerInstanceId"])
		return e
	}
	save := func(state, cmd string) error {
		tx, e := t.s.db.Begin()
		if e != nil {
			return e
		}
		defer tx.Rollback()
		if e = write(tx, state, cmd); e != nil {
			return e
		}
		if e = tx.Commit(); e != nil {
			return e
		}
		t.log.Info("approval updated", "kind", kind, "status", state)
		t.changed()
		return nil
	}
	if e := save("pending", ""); e != nil {
		return e
	}
	select {
	case <-t.stopRequested:
		req["resolvedAt"] = now()
		item["status"], item["completedAt"], item["updatedAt"] = "cancelled", req["resolvedAt"], req["resolvedAt"]
		if err := save("cancelled", ""); err != nil {
			return err
		}
		return reply("cancel", "")
	case <-ctx.Done():
		req["resolvedAt"] = now()
		item["status"] = "cancelled"
		item["completedAt"] = req["resolvedAt"]
		item["updatedAt"] = req["resolvedAt"]
		_ = save("cancelled", "")
		return ctx.Err()
	case response := <-a.answers:
		req["decision"] = response.decision
		req["resolvedAt"] = now()
		item["status"] = "completed"
		item["completedAt"] = req["resolvedAt"]
		item["updatedAt"] = req["resolvedAt"]
		e := save("resolved", response.cmd)
		if e == nil {
			e = reply(response.decision, response.feedback)
		}
		response.done <- e
		return e
	}
}
