package server

import (
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"time"

	"github.com/google/uuid"
)

func (q *queuedSubmission) restartChanges(tx *sql.Tx, model, provider, providerTurn object, ts string) ([]threadChange, error) {
	old := q.target
	previous, _, err := queuedExecution(tx, q.thread, old)
	if err != nil {
		return nil, err
	}
	if previous.attempt == nil || previous.node == nil {
		return nil, q.rejectSend("Active run " + rawString(old, "id") + " has no attempt to interrupt.")
	}
	cwd, err := turnWorkspace(tx, q.shell)
	if err != nil {
		return nil, err
	}
	var ordinal int
	if err := tx.QueryRow("SELECT coalesce(max(attempt_ordinal),0)+1 FROM orchestration_v2_projection_run_attempts WHERE run_id=?", old["id"]).Scan(&ordinal); err != nil {
		return nil, err
	}
	key := fmt.Sprintf("run:%s:attempt:%d", launchIDPart(rawString(old, "id")), ordinal)
	run := maps.Clone(old)
	run["activeAttemptId"], run["rootNodeId"] = "run-attempt:"+key, "node:"+key+":root"
	run["status"], run["modelSelection"], run["userMessageId"] = "starting", model, q.input["messageId"]
	next := newPendingExecution(run)
	next.attempt["attemptOrdinal"], next.attempt["reason"] = ordinal, "steering_restart"
	next.node["checkpointScopeId"] = "checkpoint-scope:thread:" + launchIDPart(q.thread) + ":name:root"
	previous.attempt["status"], previous.attempt["completedAt"] = "superseded", ts
	previous.node["status"], previous.node["completedAt"] = "interrupted", ts
	before := changeMeta(old["id"], old["rootNodeId"], old["providerInstanceId"], nil)
	after := changeMeta(run["id"], run["rootNodeId"], run["providerInstanceId"], nil)
	changes := messageThreadChanges(q.shell, q.input, ts)
	changes = append(changes,
		threadChange{"run-attempt.updated", ts, previous.attempt, before, nil},
		threadChange{"node.updated", ts, previous.node, before, nil},
	)
	changes = steeringSelection(changes, q.shell, model, ts)
	changes = append(changes,
		threadChange{"run.updated", ts, run, after, nil},
		threadChange{"run-attempt.created", ts, next.attempt, after, nil},
		threadChange{"node.updated", ts, next.node, after, nil},
		threadChange{"checkpoint-scope.created", ts, rootCheckpointScope(next.node, cwd, ts), after, nil},
	)
	if q.targetMessage["delegatedCompletion"] != nil {
		d := threadSettlement{tx: tx, thread: q.shell}
		if err := d.settleTaskDelivery(old["userMessageId"], ts, true); err != nil {
			return nil, err
		}
		changes = append(changes, d.changes...)
	}
	changes, err = q.appendSteeringMessage(tx, changes, run, q.message(run, ts), provider, nil, "steer", ts)
	if err != nil {
		return nil, err
	}
	q.steer.effect = object{"type": "provider-turn.restart", "runId": run["id"], "providerSessionId": provider["providerSessionId"], "providerThreadId": provider["id"], "providerTurnId": providerTurn["id"], "interruptedAttemptId": old["activeAttemptId"]}
	return changes, nil
}

func (s *Server) interruptRestart(thread, effect, owner string, attempt int, req object) error {
	session := s.liveModelTarget(thread, object{"id": req["runId"]}, object{"id": req["providerThreadId"], "providerSessionId": req["providerSessionId"]})
	if session == nil || req["providerTurnId"] != "provider-turn:provider:codex:native-turn:"+launchIDPart(session.turn) {
		return nil
	}
	if err := session.client.InterruptForRestart(session.native, session.turn); err != nil {
		return err
	}
	s.jobs.Go(func() {
		select {
		case <-s.ctx.Done():
			return
		case <-session.ended:
			return
		case <-time.After(10 * time.Second):
		}
		// A restart still owns its starting run while the old provider turn is alive.
		delay := min(30*time.Second, 100*time.Millisecond<<min(attempt-1, 9))
		ts := time.Now()
		_, err := s.db.ExecContext(s.ctx, `UPDATE orchestration_v2_effect_outbox SET status='pending', lease_owner=NULL, available_at=?, updated_at=?, last_error=?
 WHERE effect_id=? AND status='running' AND lease_owner=? AND attempt_count=? AND EXISTS(
 SELECT 1 FROM orchestration_v2_projection_provider_turns WHERE provider_turn_id=? AND status='running')`,
			iso(ts.Add(delay)), iso(ts), "Provider turn "+rawString(req, "providerTurnId")+" did not terminalize before restart.", effect, owner, attempt, req["providerTurnId"])
		if err != nil && s.ctx.Err() == nil {
			fmt.Fprintln(os.Stderr, "retry Codex turn restart:", err)
		}
		s.wakeEffects()
	})
	return nil
}

// The previous attempt owns the provider connection until its native turn ends.
func (t *turn) takeRestart(problem error) (string, bool, error) {
	if t.providerTurn == nil || t.s.ctx.Err() != nil {
		return "", false, nil
	}
	thread := rawString(t.thread, "id")
	lock := t.s.lockQueue(thread)
	defer lock.Unlock()
	var effect string
	err := t.s.exportReaders.QueryRow(`SELECT effect_id FROM orchestration_v2_effect_outbox WHERE thread_id=? AND effect_type='provider-turn.restart'
 AND status IN ('pending','running') AND json_extract(payload_json,'$.interruptedAttemptId')=? LIMIT 1`, thread, t.prepared.attempt["id"]).Scan(&effect)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	tx, err := t.s.db.BeginTx(t.s.ctx, nil)
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback()
	runs, err := storedObjects(tx, "OrchestrationV2RunJson", "SELECT payload_json FROM orchestration_v2_projection_runs WHERE run_id=? AND status='starting'", t.id)
	if err != nil || len(runs) == 0 {
		return "", false, err
	}
	run := runs[0]
	next, _, err := queuedExecution(tx, thread, run)
	if err != nil {
		return "", false, err
	}
	msgs, err := storedObjects(tx, "OrchestrationV2ConversationMessageJson", "SELECT payload_json FROM orchestration_v2_projection_messages WHERE thread_id=? AND message_id=?", thread, run["userMessageId"])
	if err != nil {
		return "", false, err
	}
	if len(msgs) == 0 || next.attempt == nil || next.node == nil {
		return "", false, errors.New("replacement attempt is missing its message or execution state")
	}
	ts := now()
	state := "completed"
	if problem != nil {
		state = "failed"
		if errors.Is(problem, errTurnInterrupted) || isInterruptFailure(problem) {
			state = "interrupted"
		}
	}
	if err := t.finishProviderTurn(tx, state, ts); err != nil {
		return "", false, err
	}
	if _, err = tx.Exec("UPDATE orchestration_v2_effect_outbox SET status='running',updated_at=? WHERE effect_id=? AND status='pending'", ts, effect); err != nil {
		return "", false, err
	}
	if err = tx.Commit(); err != nil {
		return "", false, err
	}
	msg := msgs[0]
	t.prepared, t.run, t.selection = next, run, asObject(run["modelSelection"])
	t.providerTurn, t.startEffect = nil, effect
	t.messageID, t.itemID, t.answer, t.created = uuid.NewString(), uuid.NewString(), "", ""
	t.messageOrigin, t.messageContext, t.attachments = messageOrigin(msg), asObject(msg["context"]), arrayField(msg, "attachments")
	return rawString(msg, "text"), true, nil
}
