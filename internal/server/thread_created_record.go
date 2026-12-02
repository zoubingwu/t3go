package server

import (
	"database/sql"
	"errors"
	"fmt"
)

func (s *Server) recordCreatedThread(cmd object) (object, error) {
	c := sidebarCommand{id: rawString(cmd, "commandId"), thread: rawString(cmd, "parentThreadId"), op: "thread.created.record"}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if receipt, err := c.replay(tx); err != nil || receipt != nil {
		return receipt, err
	}
	readThread := func(id string) (object, error) {
		t, err := threadRow(tx, id)
		if errors.Is(err, sql.ErrNoRows) {
			detail := "No orchestration projection exists for thread " + id + "."
			return nil, c.failure(threadProjectionCause(id, namedCause("ProjectionStoreThreadNotFoundError", detail, nil)), detail)
		}
		return t, err
	}
	parent, err := readThread(c.thread)
	if err != nil {
		return nil, err
	}
	target, err := readThread(rawString(cmd, "targetThreadId"))
	if err != nil {
		return nil, err
	}
	ts := now()
	reject := func(detail string) (object, error) {
		seq, err := threadSequence(tx, c.thread)
		if err != nil {
			return nil, err
		}
		return c.reject(tx, ts, seq, c.dispatchCause(detail), detail)
	}

	var instance string
	var providerThread, providerTurn *string
	err = tx.QueryRow(`SELECT r.provider_instance_id,r.provider_thread_id,coalesce(
  (SELECT t.provider_turn_id FROM orchestration_v2_projection_provider_turns t WHERE t.thread_id=r.thread_id AND t.run_attempt_id=json_extract(r.payload_json,'$.activeAttemptId') ORDER BY ordinal DESC LIMIT 1),
  (SELECT t.provider_turn_id FROM orchestration_v2_projection_run_attempts a JOIN orchestration_v2_projection_provider_turns t ON t.provider_turn_id=a.provider_turn_id AND t.thread_id=r.thread_id WHERE a.attempt_id=json_extract(r.payload_json,'$.activeAttemptId')))
 FROM orchestration_v2_projection_runs r JOIN orchestration_v2_projection_nodes n ON n.thread_id=r.thread_id AND n.run_id=r.run_id AND n.node_id=json_extract(r.payload_json,'$.rootNodeId')
 WHERE r.thread_id=? AND r.run_id=? AND n.node_id=?`, c.thread, cmd["parentRunId"], cmd["parentNodeId"]).Scan(&instance, &providerThread, &providerTurn)
	if errors.Is(err, sql.ErrNoRows) {
		return reject(fmt.Sprintf("Parent node %s is not the root of run %s.", cmd["parentNodeId"], cmd["parentRunId"]))
	}
	if err != nil {
		return nil, err
	}
	if parent["projectId"] != target["projectId"] {
		return reject(fmt.Sprintf("Target thread %s belongs to another project.", target["id"]))
	}
	if run := cmd["targetRunId"]; run != nil {
		var belongs bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_runs WHERE thread_id=? AND run_id=?)", target["id"], run).Scan(&belongs); err != nil {
			return nil, err
		}
		if !belongs {
			return reject(fmt.Sprintf("Target run %s does not belong to thread %s.", run, target["id"]))
		}
	}
	model := asObject(target["modelSelection"])
	item := object{"id": "turn-item:created-thread:" + launchIDPart(c.id), "threadId": c.thread, "runId": cmd["parentRunId"], "nodeId": cmd["parentNodeId"],
		"providerThreadId": providerThread, "providerTurnId": providerTurn, "nativeItemRef": nil, "parentItemId": nil,
		"type": "thread_created", "status": "completed", "title": target["title"], "startedAt": ts, "updatedAt": ts, "completedAt": ts,
		"targetThreadId": target["id"], "targetRunId": cmd["targetRunId"], "targetProviderInstanceId": model["instanceId"], "targetModel": model["model"]}
	if err = positionUpdatedItem(tx, c.thread, item); err != nil {
		return nil, err
	}
	meta := changeMeta(cmd["parentRunId"], cmd["parentNodeId"], instance, nil)
	result, err := c.commitChanges(tx, []threadChange{{"turn-item.updated", ts, item, meta, nil}}, ts, 0)
	if err == nil {
		s.notify("thread/" + c.thread)
		s.notify("shell")
	}
	return result, err
}
