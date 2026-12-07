package server

import (
	"database/sql"
	"slices"
	"time"

	"t3go/internal/codex"
)

type assistantReply struct {
	native, phase, delivery, text, started string
	lastFlush                              time.Time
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
	if f.Method == "item/completed" && item["delivery"] == "async" {
		if questions := arrayField(item, "questions"); len(questions) != 0 {
			if err := t.openCodexAsyncQuestion(id, questions); err != nil {
				return err
			}
			t.replies = slices.DeleteFunc(t.replies, func(r *assistantReply) bool { return r.native == id })
			return nil
		}
	}
	r := t.providerReply(id)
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
	r.text += delta
	if time.Since(r.lastFlush) < 200*time.Millisecond {
		return nil
	}
	return t.flushReply(r, false)
}

func (t *turn) flushReply(r *assistantReply, completed bool) error {
	tx, err := t.s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = t.writeProviderReply(tx, r, completed); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if completed {
		t.replies = slices.DeleteFunc(t.replies, func(v *assistantReply) bool { return v == r })
	} else {
		r.lastFlush = time.Now()
	}
	t.changed()
	return nil
}

func (t *turn) writeProviderReply(tx *sql.Tx, r *assistantReply, completed bool) error {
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
	save := func(kind string, payload object) error {
		return storeSystemThreadChange(tx, thread, threadChange{kind, ts, payload, meta, nil})
	}
	node := object{
		"id": nodeID, "threadId": thread, "runId": run,
		"parentNodeId": root, "rootNodeId": root,
		"kind": "assistant_message", "countsForRun": false, "status": status,
		"providerThreadId": providerThread, "providerTurnId": t.providerTurn["id"], "nativeItemRef": ref,
		"runtimeRequestId": nil, "checkpointScopeId": nil,
		"startedAt": r.started, "completedAt": ended,
	}
	if err := save("node.updated", node); err != nil {
		return err
	}
	if completed {
		message := object{
			"id": messageID, "threadId": thread, "runId": run, "nodeId": nodeID,
			"role": "assistant", "createdBy": "agent", "creationSource": "provider", "text": r.text,
			"attachments": []any{}, "streaming": false, "createdAt": r.started, "updatedAt": ts,
		}
		if err := save("message.updated", message); err != nil {
			return err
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
	return save("turn-item.updated", item)
}
