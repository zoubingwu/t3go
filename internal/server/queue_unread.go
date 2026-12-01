package server

import (
	"fmt"
	"os"
)

const unreadSteerRows = ` FROM orchestration_v2_projection_turn_items i
 JOIN orchestration_v2_projection_runs r ON r.run_id=i.run_id AND r.thread_id=i.thread_id
 WHERE i.type='user_message' AND i.status='pending' AND r.status IN ('completed','interrupted','failed','cancelled')
 AND CASE WHEN json_valid(i.payload_json) THEN json_extract(i.payload_json,'$.inputIntent') IN ('steer','promoted_queued_to_steer') ELSE 0 END`

func (s *Server) recoverUnreadSteers() error {
	threads, err := legacyRowsFrom(s.exportReaders, `SELECT thread_id FROM orchestration_v2_projection_threads WHERE deleted_at IS NULL
 AND thread_id IN (SELECT i.thread_id`+unreadSteerRows+`) ORDER BY updated_at,thread_id`)
	if err != nil {
		return err
	}
	for _, t := range threads {
		id := rawString(t, "thread_id")
		lock := s.lockQueue(id)
		err := s.reconcileUnreadSteers(id, "")
		lock.Unlock()
		if err != nil {
			fmt.Fprintln(os.Stderr, "recover unread steering messages:", err)
		}
	}
	return nil
}

// The caller holds the thread's dispatch lock. Read the original positions before
// any follow-up creates a new run and changes the tail of the queue.
func (s *Server) reconcileUnreadSteers(thread, ended string) error {
	filter := " AND i.thread_id=?1"
	args := []any{thread}
	if ended != "" {
		filter += " AND r.run_id=?2"
		args = append(args, ended)
	}
	items, err := objects(s.exportReaders, `WITH unread AS (
 SELECT i.payload_json AS item, i.ordinal, r.payload_json AS run, r.run_id,
 json_extract(i.payload_json,'$.messageId') AS mid`+unreadSteerRows+filter+`
 AND NOT (r.status='completed' AND json_extract(r.payload_json,'$.checkpointId') IS NULL
 AND EXISTS(SELECT 1 FROM orchestration_v2_effect_outbox WHERE effect_id='effect:checkpoint.capture:'||r.run_id AND status IN ('pending','running')))
 ), candidates AS (
 SELECT u.*, m.payload_json AS message,
 EXISTS(SELECT 1 FROM orchestration_v2_projection_turn_items WHERE thread_id=?1 AND run_id=u.run_id AND type='run_interrupt_request') AS stopped,
 (SELECT payload_json FROM orchestration_v2_effect_outbox WHERE thread_id=?1 AND effect_type='provider-turn.steer'
 AND json_extract(payload_json,'$.messageId')=u.mid ORDER BY rowid LIMIT 1) AS steer
 FROM unread u JOIN orchestration_v2_projection_messages m ON m.message_id=u.mid AND m.run_id=u.run_id AND m.thread_id=?1
 ), bounds AS (
 SELECT *, coalesce(json_extract(steer,'$.steerFollowUpAfterRunOrdinal'),
   (SELECT max(ordinal) FROM orchestration_v2_projection_runs WHERE thread_id=?1)) AS watermark,
   (SELECT min(ordinal)-1 FROM orchestration_v2_projection_runs
    WHERE thread_id=?1 AND json_extract(payload_json,'$.userMessageId')=mid) AS before_promoted
 FROM candidates
 ), placed AS (
 SELECT *, max(0,min(watermark,coalesce(before_promoted,watermark))) AS pos FROM bounds)
 SELECT json_object('item',json(item),'run',json(run),'message',json(message),'steer',json(steer),'after',pos,'stopped',stopped)
 FROM placed ORDER BY stopped DESC, CASE WHEN stopped THEN 0 ELSE pos END,ordinal`, args...)
	if err != nil {
		return err
	}
	for _, row := range items {
		item, run, msg := asObject(row["item"]), asObject(row["run"]), asObject(row["message"])
		if row["stopped"] == float64(1) {
			if err := s.cancelUnreadSteer(thread, item, run, msg); err != nil {
				return err
			}
			continue
		}
		cmd := steerFollowUp(thread, "command:unread-steer:"+rawString(run, "id")+":"+rawString(msg, "id"), "queue_after_active", msg)
		cmd["steerFollowUpOfRunId"], cmd["steerFollowUpAfterRunOrdinal"] = run["id"], row["after"]
		if msg["followsThreadSelection"] != true {
			cmd["modelSelection"] = run["modelSelection"]
			if model := asObject(row["steer"])["modelSelection"]; model != nil {
				cmd["modelSelection"] = model
			}
		}
		// Stored attachments have already been claimed for this same message.
		if _, err := s.beginWorkspaceTurn(cmd, nil, nil, nil, nil); err != nil {
			fmt.Fprintln(os.Stderr, "requeue unread steering message:", err)
			continue
		}
		if err := s.deliverQueuedTurn(thread, queueStart{latestEnded: true}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) cancelUnreadSteer(thread string, item, run, msg object) error {
	tx, err := s.db.BeginTx(s.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ts := now()
	item["status"], item["completedAt"], item["updatedAt"] = "cancelled", ts, ts
	notice := object{
		"id":       "turn-item:run:" + launchIDPart(rawString(run, "id")) + ":signal:" + launchIDPart("unread-steer:"+rawString(msg, "id")),
		"threadId": thread, "runId": run["id"], "nodeId": item["nodeId"], "providerThreadId": item["providerThreadId"], "providerTurnId": item["providerTurnId"],
		"nativeItemRef": nil, "parentItemId": nil, "ordinal": item["ordinal"], "type": "system_notice", "status": "completed", "title": "Steer delivery not confirmed",
		"message":   `The agent did not confirm reading your steer before Stop. It may not have been delivered. Resend it if needed: "` + rawString(msg, "text") + `"`,
		"startedAt": ts, "completedAt": ts, "updatedAt": ts,
	}
	meta := changeMeta(run["id"], item["nodeId"], run["providerInstanceId"], nil)
	for _, p := range []object{item, notice} {
		if err := storeSystemThreadChange(tx, thread, threadChange{"turn-item.updated", ts, p, meta, nil}); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.notify("thread/" + thread)
	s.notify("shell")
	return nil
}
