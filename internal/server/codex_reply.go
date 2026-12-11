package server

import (
	"database/sql"
	"errors"
	"slices"
	"sync"
	"time"

	"t3go/internal/codex"
)

type assistantReply struct {
	native, phase, delivery, text, started string

	// The provider owns the text above. A timer only sees its pending update.
	mu        sync.Mutex
	pending   *replyUpdate
	timer     *time.Timer
	lastFlush time.Time
	flushErr  error
}

func (t *turn) codexReplyNotification(f codex.Frame) error {
	if t.providerTurn == nil || rawString(f.Params, "turnId") != asObject(t.providerTurn["nativeTurnRef"])["nativeId"] {
		return nil
	}
	item := asObject(f.Params["item"])
	id := rawString(item, "id")
	if f.Method == "item/agentMessage/delta" {
		id = rawString(f.Params, "itemId")
	}
	if id == "" {
		return nil
	}
	r := t.providerReply(id)
	if f.Method == "item/completed" && item["delivery"] == "async" {
		if questions := arrayField(item, "questions"); len(questions) != 0 {
			if err := r.stopFlush(); err != nil {
				return err
			}
			if err := t.openCodexAsyncQuestion(id, questions); err != nil {
				return err
			}
			t.replies = slices.DeleteFunc(t.replies, func(r *assistantReply) bool { return r.native == id })
			return nil
		}
	}
	if phase := rawString(item, "phase"); phase == "commentary" || phase == "final_answer" {
		r.phase = phase
	}
	if item["delivery"] == "async" {
		r.delivery = "async"
	}
	switch f.Method {
	case "item/started":
		return nil
	case "item/agentMessage/delta":
		return t.appendReplyText(r, rawString(f.Params, "delta"))
	case "item/completed":
		if final, ok := item["text"].(string); ok {
			r.text = final
		}
	}

	return t.flushReply(r, f.Method == "item/completed")
}

func (t *turn) providerReply(id string) *assistantReply {
	i := slices.IndexFunc(t.replies, func(v *assistantReply) bool { return v.native == id })
	if i < 0 {
		i = len(t.replies)
		t.replies = append(t.replies, &assistantReply{native: id})
	}
	return t.replies[i]
}

func (t *turn) appendReplyText(r *assistantReply, delta string) error {
	if delta == "" {
		return nil
	}
	r.text += delta
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.flushErr != nil {
		return r.flushErr
	}
	if r.pending != nil {
		r.pending.item["text"] = r.text
		return nil
	}
	update := t.replyUpdate(r, false)
	delay := time.Until(r.lastFlush.Add(200 * time.Millisecond))
	if delay <= 0 {
		r.flushErr = t.s.flushReplyUpdate(update)
		r.lastFlush = time.Now()
		return r.flushErr
	}
	r.pending = update
	r.timer = time.AfterFunc(delay, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.pending != update {
			return
		}
		update.item["updatedAt"] = now()
		r.flushErr = t.s.flushReplyUpdate(update)
		r.lastFlush = time.Now()
		r.pending, r.timer = nil, nil
	})
	return nil
}

func (r *assistantReply) stopFlush() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.timer != nil {
		r.timer.Stop()
		r.pending, r.timer = nil, nil
	}
	return r.flushErr
}

func (t *turn) stopReplyFlushes(problem error) error {
	for _, r := range t.replies {
		if err := r.stopFlush(); err != nil && problem == nil {
			problem = err
		}
	}
	return problem
}

func (t *turn) flushReply(r *assistantReply, completed bool) error {
	if err := r.stopFlush(); err != nil {
		return err
	}
	if err := t.s.flushReplyUpdate(t.replyUpdate(r, completed)); err != nil {
		return err
	}
	if completed {
		t.replies = slices.DeleteFunc(t.replies, func(v *assistantReply) bool { return v == r })
	} else {
		r.lastFlush = time.Now()
	}
	return nil
}

type replyUpdate struct {
	node, message, item, meta object
	attempt                   any
}

func (s *Server) flushReplyUpdate(update *replyUpdate) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if update.item["streaming"] == true {
		// An external stop or deletion can commit while text is waiting to flush.
		err := checkTurnStart(tx, update.item["threadId"], update.item["runId"], update.attempt)
		if errors.Is(err, errTurnInterrupted) || errors.Is(err, errDeletedTurn) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	if err = update.write(tx); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.signalStream("thread/"+rawString(update.item, "threadId"), false)
	s.signalStream("shell", false)
	return nil
}

func (u *replyUpdate) write(tx *sql.Tx) error {
	thread, ts := rawString(u.item, "threadId"), rawString(u.item, "updatedAt")
	save := func(kind string, payload object) error {
		return storeSystemThreadChange(tx, thread, threadChange{kind, ts, payload, u.meta, nil})
	}
	if err := save("node.updated", u.node); err != nil {
		return err
	}
	if u.message != nil {
		if err := save("message.updated", u.message); err != nil {
			return err
		}
	}
	return save("turn-item.updated", u.item)
}

func (t *turn) replyUpdate(r *assistantReply, completed bool) *replyUpdate {
	thread, ts := rawString(t.thread, "id"), now()
	if r.started == "" {
		r.started = ts
	}
	key := r.native
	strength := "strong"
	if t.driver == "kiro" {
		key = "provider-instance:" + rawString(t.selection, "instanceId") + ":" + key
		strength = "weak"
	}
	suffix := ":provider:" + t.driver + ":native-item:" + launchIDPart(key)
	nodeID, messageID := "node"+suffix, "message"+suffix
	root, providerThread, run := t.run["rootNodeId"], t.run["providerThreadId"], t.run["id"]
	ref := object{"driver": t.driver, "nativeId": r.native, "strength": strength}
	status := "running"
	var ended any
	if completed {
		status, ended = "completed", ts
	}
	meta := changeMeta(run, nodeID, t.run["providerInstanceId"], t.driver)
	node := object{
		"id": nodeID, "threadId": thread, "runId": run,
		"parentNodeId": root, "rootNodeId": root,
		"kind": "assistant_message", "countsForRun": false, "status": status,
		"providerThreadId": providerThread, "providerTurnId": t.providerTurn["id"], "nativeItemRef": ref,
		"runtimeRequestId": nil, "checkpointScopeId": nil,
		"startedAt": r.started, "completedAt": ended,
	}
	var message object
	if completed {
		message = object{
			"id": messageID, "threadId": thread, "runId": run, "nodeId": nodeID,
			"role": "assistant", "createdBy": "agent", "creationSource": "provider", "text": r.text,
			"attachments": []any{}, "streaming": false, "createdAt": r.started, "updatedAt": ts,
		}
	}
	item := object{
		"id": "turn-item" + suffix, "threadId": thread, "runId": run, "nodeId": nodeID,
		"providerThreadId": providerThread, "providerTurnId": t.providerTurn["id"], "nativeItemRef": ref,
		"parentItemId": nil, "status": status, "title": nil,
		"startedAt": r.started, "completedAt": ended, "updatedAt": ts,
		"type": "assistant_message", "messageId": messageID, "text": r.text, "streaming": !completed,
	}
	if r.phase != "" {
		item["phase"] = r.phase
	}
	if r.delivery != "" {
		item["delivery"] = r.delivery
	}
	return &replyUpdate{node: node, message: message, item: item, meta: meta, attempt: t.run["activeAttemptId"]}
}
