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
	decision, cmd string
	done          chan error
}
type approval struct {
	thread  string
	answers chan approvalAnswer
	closed  chan struct{}
}

func (s *Server) answer(cmd object) (object, error) {
	id, thread, decision, command := str(cmd, "requestId"), str(cmd, "threadId"), str(cmd, "decision"), str(cmd, "commandId")
	if command == "" || !slices.Contains([]string{"accept", "acceptForSession", "decline", "cancel"}, decision) {
		return nil, errors.New("unsupported approval decision")
	}
	s.mu.Lock()
	a := s.approvals[id]
	s.mu.Unlock()
	if a == nil || a.thread != thread {
		return nil, errors.New("approval is no longer pending")
	}
	reply := approvalAnswer{decision: decision, cmd: command, done: make(chan error, 1)}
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
	kind := "command"
	if f.Method == "item/fileChange/requestApproval" {
		kind = "file-change"
	} else if f.Method != "item/commandExecution/requestApproval" {
		return fmt.Errorf("unsupported Codex approval %q", f.Method)
	}
	id, node, itemID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	thread := str(t.thread, "id")
	ts := now()
	req := object{"id": id, "nodeId": node, "providerTurnId": nil, "nativeRequestRef": object{"driver": "codex", "nativeId": string(f.ID), "strength": "strong"}, "kind": kind, "status": "pending", "createdAt": ts, "resolvedAt": nil, "responseCapability": object{"type": "live", "providerSessionId": t.run["id"]}}
	item := object{"id": itemID, "threadId": thread, "runId": t.run["id"], "nodeId": node, "providerThreadId": t.run["providerThreadId"], "providerTurnId": nil, "nativeItemRef": nil, "parentItemId": nil, "status": "waiting", "type": "approval_request", "title": nil, "startedAt": ts, "completedAt": nil, "updatedAt": ts, "requestId": id, "requestKind": kind}
	if reason := str(f.Params, "reason"); reason != "" {
		item["reason"] = reason
	}
	if cmd := str(f.Params, "command"); cmd != "" {
		item["prompt"] = cmd
	}
	a := &approval{thread: thread, answers: make(chan approvalAnswer), closed: make(chan struct{})}
	t.s.mu.Lock()
	t.s.approvals[id] = a
	t.s.mu.Unlock()
	defer func() { t.s.mu.Lock(); delete(t.s.approvals, id); close(a.closed); t.s.mu.Unlock() }()
	write := func(tx *sql.Tx, state, command string) error {
		req["status"] = state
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
		return client.Reply(f, object{"decision": "cancel"})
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
			e = client.Reply(f, object{"decision": response.decision})
		}
		response.done <- e
		return e
	}
}
