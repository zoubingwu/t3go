package server

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
)

const runtimeQueueCandidates = `SELECT thread_id FROM orchestration_v2_projection_threads WHERE deleted_at IS NULL AND thread_id IN (
WITH pending_provider_threads AS MATERIALIZED (
  SELECT provider_thread_id, thread_id, owner_node_id
  FROM orchestration_v2_projection_provider_threads
  WHERE status = 'active'
    OR CASE WHEN json_valid(payload_json)
      THEN json_array_length(payload_json, '$.pendingBackgroundTasks') > 0
      ELSE 0 END
)
SELECT thread_id FROM orchestration_v2_projection_runs
WHERE status IN ('preparing', 'starting', 'running', 'waiting')
UNION
-- A held queue already went through recovery; rereading it on
-- every boot costs a projection read per held thread.
SELECT thread_id FROM orchestration_v2_projection_runs
WHERE status = 'queued'
  AND CASE WHEN json_valid(payload_json)
    THEN json_extract(payload_json, '$.queueHeld') IS NOT 1
    ELSE 1 END
UNION
SELECT thread_id FROM orchestration_v2_projection_runtime_requests
WHERE status = 'pending'
UNION
-- One bound thread stops a session; the other arms select the
-- bound threads with work, so idle threads on a shared session stay out.
SELECT (
  SELECT bindings.thread_id
  FROM orchestration_v2_projection_provider_session_bindings AS bindings
  JOIN orchestration_v2_projection_threads AS threads
    ON threads.thread_id = bindings.thread_id
  WHERE bindings.provider_session_id = sessions.provider_session_id
    AND threads.deleted_at IS NULL
  ORDER BY bindings.thread_id LIMIT 1
)
FROM orchestration_v2_projection_provider_sessions AS sessions
WHERE sessions.status NOT IN ('stopped', 'error')
  OR (sessions.status = 'error' AND CASE WHEN json_valid(sessions.payload_json)
    THEN json_array_length(sessions.payload_json, '$.extensionStatuses') > 0
    ELSE 0 END)
UNION
-- A detach drops the binding but keeps the session's status.
SELECT sessions.thread_id
FROM orchestration_v2_projection_provider_sessions AS sessions
WHERE sessions.status NOT IN ('stopped', 'error')
  AND sessions.thread_id IS NOT NULL
  AND NOT EXISTS (
    SELECT 1 FROM orchestration_v2_projection_provider_session_bindings AS bindings
    WHERE bindings.provider_session_id = sessions.provider_session_id
  )
UNION
SELECT thread_id FROM pending_provider_threads
UNION
SELECT nodes.thread_id FROM pending_provider_threads
CROSS JOIN orchestration_v2_projection_nodes AS nodes
  ON nodes.node_id = pending_provider_threads.owner_node_id
UNION
SELECT subagents.thread_id FROM pending_provider_threads
CROSS JOIN orchestration_v2_projection_subagents AS subagents
  ON subagents.provider_thread_id = pending_provider_threads.provider_thread_id
-- A delegated task's provider thread belongs to its child thread.
WHERE subagents.origin = 'provider_native'
UNION
SELECT subagents.child_thread_id FROM orchestration_v2_projection_subagents AS subagents
WHERE subagents.child_thread_id IS NOT NULL
  AND EXISTS (
    SELECT 1 FROM orchestration_v2_projection_nodes AS node
      INDEXED BY orchestration_v2_projection_nodes_live_idx
    WHERE node.thread_id = subagents.child_thread_id
      AND node.status IN ('pending', 'starting', 'running', 'waiting')
      AND node.run_id IS NULL
      AND node.kind = 'root_turn'
  )
UNION
-- No native subagent outlives the provider process that ran it.
SELECT thread_id FROM orchestration_v2_projection_subagents
WHERE origin = 'provider_native'
  AND status IN ('pending', 'running', 'waiting')
UNION
SELECT item.thread_id FROM orchestration_v2_projection_turn_items AS item
WHERE NOT EXISTS (
    SELECT 1 FROM orchestration_v2_projection_runs AS run
    WHERE run.run_id = item.run_id AND run.status = 'rolled_back'
  )
  AND type IN ('command_execution', 'dynamic_tool', 'subagent')
  AND status IN ('pending', 'running', 'waiting')
UNION
SELECT thread_id FROM orchestration_v2_effect_outbox
WHERE status IN ('pending', 'running')
) ORDER BY updated_at,thread_id`

const processBoundEffects = `'provider-session.apply-model-selection','provider-session.apply-thread-title','provider-turn.start',
 'provider-turn.interrupt','provider-turn.steer','provider-turn.restart','runtime-request.respond'`
const replayableEffects = `'provider-runtime.continue','provider-session.detach','provider-thread.rollback','checkpoint.capture',
 'scheduled-tasks.cleanup','terminal.cleanup','preview.cleanup','attachment.cleanup','thread-content.purge',
 'thread-title.generate','delegated-tasks.stop'`

func (s *Server) recoverRuntimeQueues(ctx context.Context, trigger string) error {
	rows, err := s.db.QueryContext(ctx, runtimeQueueCandidates)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	batchSize := 1
	if trigger == "shutdown" {
		batchSize = 32
	}
	for group := range slices.Chunk(ids, batchSize) {
		if err = s.recoverQueueGroup(ctx, group, trigger); err != nil {
			return err
		}
	}
	ts := now()
	if _, err = s.db.ExecContext(ctx, `UPDATE orchestration_v2_effect_outbox SET status='cancelled',lease_owner=NULL,
 completed_at=?,updated_at=?,last_error='Cancelled because the server process ended before the effect completed.'
 WHERE status IN ('pending','running') AND effect_type IN (`+processBoundEffects+`)`, ts, ts); err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE orchestration_v2_effect_outbox SET status='pending',lease_owner=NULL,
 available_at=?,updated_at=?,last_error='Requeued after the previous server process ended.'
 WHERE status='running' AND effect_type IN (`+replayableEffects+`)`, ts, ts)
	return err
}

func (s *Server) recoverQueueGroup(ctx context.Context, ids []string, trigger string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	action := "restarted"
	if trigger == "shutdown" {
		action = "shut down"
	}
	for _, id := range ids {
		ts := now()
		cmd := sidebarCommand{id: "command:runtime-reconcile:" + trigger + ":" + id + ":" + ts, thread: id, op: "provider-runtime.reconcile"}
		changes, err := recoveryQueueChanges(tx, id, ts, trigger)
		if err != nil {
			return err
		}
		if len(changes) > 0 {
			if _, err = cmd.recordChanges(tx, changes, ts, 0); err != nil {
				return recoveryWriteError(err)
			}
		}
		at := now()
		_, err = tx.ExecContext(ctx, `UPDATE orchestration_v2_effect_outbox SET status='cancelled',lease_owner=NULL,
 completed_at=?,updated_at=?,last_error=? WHERE thread_id=? AND status IN ('pending','running') AND effect_type IN (`+processBoundEffects+`)`,
			at, at, "Cancelled because the server "+action+" before the provider work completed.", id)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Recovery runs outside the RPC dispatcher and reports the underlying event sink error.
func recoveryWriteError(err error) error {
	var failure *rpcFailure
	if !errors.As(err, &failure) {
		return err
	}
	dispatch, _ := failure.value["cause"].(object)
	cause, _ := dispatch["cause"].(object)
	if cause == nil {
		return err
	}
	var chain []object
	for cause != nil {
		chain = append(chain, cause)
		cause, _ = cause["cause"].(object)
	}
	var detail string
	for _, entry := range slices.Backward(chain) {
		label := rawString(entry, "name") + ": " + rawString(entry, "message")
		if detail != "" {
			label += " (cause: " + detail + ")"
		}
		detail = label
	}
	return fmt.Errorf("ProviderRuntimeRecoveryError: Provider runtime recovery failed during reconcile. (cause: %s)", detail)
}

// A provider acknowledgement from any attempt rules out rewinding a running prompt.
// A starting prompt with no start time still checks for an open turn of its active attempt.
const recoverableUserStarts = `SELECT r.payload_json FROM orchestration_v2_projection_runs r
 JOIN orchestration_v2_projection_messages m ON m.thread_id=r.thread_id AND m.message_id=json_extract(r.payload_json,'$.userMessageId')
 WHERE r.thread_id=? AND r.status IN ('starting','running')
 AND json_extract(m.payload_json,'$.createdBy')='user'
 AND json_type(m.payload_json,'$.scheduledTaskId') IS NULL AND json_type(m.payload_json,'$.notification') IS NULL
 AND json_type(m.payload_json,'$.delegatedCompletion') IS NULL AND json_type(r.payload_json,'$.restartContinuationOfRunId') IS NULL
 AND ((r.status='starting' AND json_extract(r.payload_json,'$.startedAt') IS NULL)
 OR (json_extract(r.payload_json,'$.activeAttemptId') IS NOT NULL AND NOT EXISTS (
 SELECT 1 FROM orchestration_v2_projection_provider_turns pt WHERE pt.thread_id=r.thread_id AND
 (pt.run_attempt_id=json_extract(r.payload_json,'$.activeAttemptId') OR pt.run_attempt_id IN
 (SELECT a.attempt_id FROM orchestration_v2_projection_run_attempts a WHERE a.run_id=r.run_id)))))
 AND NOT EXISTS (SELECT 1 FROM orchestration_v2_projection_provider_turns pt WHERE pt.thread_id=r.thread_id
 AND pt.status IN ('pending','starting','running','waiting') AND pt.run_attempt_id IS json_extract(r.payload_json,'$.activeAttemptId')
 AND (pt.run_attempt_id IN (SELECT attempt_id FROM orchestration_v2_projection_run_attempts WHERE thread_id=r.thread_id)
 OR (pt.run_attempt_id IS NULL AND pt.node_id IN (SELECT node_id FROM orchestration_v2_projection_nodes
 WHERE thread_id=r.thread_id AND run_id IS NULL AND kind='root_turn' AND status IN ('pending','running','waiting')))))
 AND NOT EXISTS (SELECT 1 FROM orchestration_v2_projection_runtime_requests req JOIN orchestration_v2_projection_nodes n
 ON n.node_id=req.node_id WHERE req.thread_id=r.thread_id AND req.status='pending' AND n.run_id=r.run_id
 AND n.status IN ('pending','starting','running','waiting'))
 ORDER BY r.ordinal`

func queueNumber(r object, key string) float64 {
	value := r[key]
	if value == nil {
		value = r["ordinal"]
	}
	switch n := value.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	default:
		return 0
	}
}

func queueDeliveryOrder(runs []object, msgs map[string]object) []object {
	slices.SortStableFunc(runs, func(a, b object) int {
		return cmp.Or(cmp.Compare(queueNumber(a, "queuePosition"), queueNumber(b, "queuePosition")), cmp.Compare(queueNumber(a, "ordinal"), queueNumber(b, "ordinal")))
	})
	var completions, messages []object
	for _, run := range runs {
		if msgs[rawString(run, "userMessageId")]["delegatedCompletion"] != nil {
			completions = append(completions, run)
		} else {
			messages = append(messages, run)
		}
	}
	out := make([]object, 0, len(runs))
	for len(completions) > 0 && len(messages) > 0 {
		left, _ := legacyTime(rawString(completions[0], "requestedAt"))
		right, _ := legacyTime(rawString(messages[0], "requestedAt"))
		if left <= right {
			out = append(out, completions[0])
			completions = completions[1:]
		} else {
			out = append(out, messages[0])
			messages = messages[1:]
		}
	}
	out = append(out, completions...)
	return append(out, messages...)
}

func recoveryQueueChanges(tx *sql.Tx, id, ts, trigger string) ([]threadChange, error) {
	retry, err := storedObjects(tx, "OrchestrationV2RunJson", recoverableUserStarts, id)
	if err != nil {
		return nil, err
	}
	queue, err := storedObjects(tx, "OrchestrationV2RunJson", `SELECT payload_json FROM orchestration_v2_projection_runs WHERE thread_id=? AND status='queued' ORDER BY ordinal`, id)
	if err != nil {
		return nil, err
	}
	requests, protected, err := recoverRuntimeRequests(tx, id, ts, trigger)
	if err != nil {
		return nil, err
	}
	msgs, err := storedObjects(tx, "OrchestrationV2ConversationMessageJson", `SELECT payload_json FROM orchestration_v2_projection_messages WHERE thread_id=? AND message_id IN (SELECT value FROM json_each(?))`, id, jsonValue(cohortIDs(queue, "userMessageId")))
	if err != nil {
		return nil, err
	}
	byID := map[string]object{}
	for _, m := range msgs {
		byID[rawString(m, "id")] = m
	}
	changes, err := rewindQueuePrompts(tx, id, ts, retry)
	if err != nil {
		return nil, err
	}
	held := append(slices.Clone(retry), queueDeliveryOrder(queue, byID)...)
	var buffered []object
	for i, r := range held {
		m := byID[rawString(r, "userMessageId")]
		if m["createdBy"] == "agent" && m["creationSource"] == "provider" && m["notification"] != nil && m["delegatedCompletion"] == nil {
			buffered = append(buffered, r)
			continue
		}
		if r["queueHeld"] == true && len(retry) == 0 {
			continue
		}
		r["status"], r["queueHeld"] = "queued", true
		if len(retry) > 0 {
			r["queuePosition"] = i + 1
		}
		changes = append(changes, threadChange{"run.updated", ts, r, changeMeta(r["id"], nil, r["providerInstanceId"], nil), nil})
	}
	changes = append(changes, requests...)
	interrupted, err := storedObjects(tx, "OrchestrationV2RunJson", `SELECT payload_json FROM orchestration_v2_projection_runs r
 WHERE thread_id=?1 AND status IN ('preparing','starting','running','waiting')
 AND run_id NOT IN (SELECT value FROM json_each(?2))
 AND NOT (status='waiting' AND EXISTS (SELECT 1 FROM orchestration_v2_effect_outbox e WHERE
 e.command_id='command:effect:checkpoint.capture:'||r.run_id AND e.status IN ('pending','running')
 AND e.effect_type='checkpoint.capture' AND json_extract(e.payload_json,'$.runId')=r.run_id)) ORDER BY ordinal`, id, jsonValue(cohortIDs(retry, "id")))
	if err != nil {
		return nil, err
	}
	for _, r := range append(interrupted, buffered...) {
		notice := r["status"] != "queued" && !(r["startedAt"] == nil && r["usageLimitContinuationOfRunId"] != nil)
		updates, err := cancelLostRun(tx, id, ts, r, protected)
		if err != nil {
			return nil, err
		}
		changes = append(changes, updates...)
		if notice {
			changes = append(changes, recoveryNotice(r, ts, trigger))
		}
	}
	return recoverBackgroundWork(tx, id, ts, changes, interrupted, buffered)
}
