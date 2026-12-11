package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"reflect"
	"time"

	"github.com/google/uuid"
)

func (c sidebarCommand) restartChanges(tx *sql.Tx, changes []threadChange, thread, old, originalMessage, msg, model, provider, providerTurn object, ts string) ([]threadChange, error) {
	previous, _, err := queuedExecution(tx, c.thread, old)
	if err != nil {
		return nil, err
	}
	if previous.attempt == nil || previous.node == nil {
		detail := "Active run " + rawString(old, "id") + " has no attempt to interrupt."
		return nil, c.failure(c.dispatchCause(detail), detail)
	}
	cwd, err := turnWorkspace(tx, thread)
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
	run["status"], run["modelSelection"], run["userMessageId"] = "starting", model, msg["id"]
	var replacement string
	var handoff *providerHandoff
	nextProvider := provider
	if model["instanceId"] != old["providerInstanceId"] {
		settings, err := c.steer.server.runtimeSettings()
		if err != nil {
			return nil, err
		}
		id := rawString(model, "instanceId")
		from, to := configuredProvider(settings, rawString(old, "providerInstanceId")), configuredProvider(settings, id)
		if !projectProviderEnabled(settings, rawString(thread, "projectId"), id) {
			return nil, c.selectionRefusal("The target provider instance is unavailable.")
		}
		if from.driver != "codex" || to.driver != "codex" {
			return nil, errors.New("a context handoff to this provider driver is unavailable")
		}
		if to.key == from.key && provider["nativeThreadRef"] != nil {
			replacement = "provider-session:provider-instance:" + launchIDPart(id) + ":thread:" + launchIDPart(c.thread) + ":" + uuid.NewString()
			nextProvider = maps.Clone(provider)
			nextProvider["providerSessionId"], nextProvider["providerInstanceId"], nextProvider["status"], nextProvider["updatedAt"] = replacement, id, "not_loaded", ts
		} else {
			handoff, err = prepareProviderHandoff(tx, c.thread, run, model, provider, providerTurn, msg, ordinal, ts)
			if err != nil {
				return nil, err
			}
			nextProvider = handoff.provider
			run["providerThreadId"], run["contextHandoffId"] = nextProvider["id"], handoff.record["id"]
		}
		run["providerInstanceId"] = id
	}
	next := newPendingExecution(run)
	next.attempt["attemptOrdinal"], next.attempt["reason"] = ordinal, "steering_restart"
	next.node["checkpointScopeId"] = "checkpoint-scope:thread:" + launchIDPart(c.thread) + ":name:root"
	previous.attempt["status"], previous.attempt["completedAt"] = "superseded", ts
	previous.node["status"], previous.node["completedAt"] = "interrupted", ts
	before := changeMeta(old["id"], old["rootNodeId"], old["providerInstanceId"], nil)
	after := changeMeta(run["id"], run["rootNodeId"], run["providerInstanceId"], nil)
	changes = append(changes,
		threadChange{"run-attempt.updated", ts, previous.attempt, before, nil},
		threadChange{"node.updated", ts, previous.node, before, nil},
	)
	if model["instanceId"] == old["providerInstanceId"] {
		changes = steeringSelection(changes, thread, model, ts)
	} else {
		snapshot := maps.Clone(thread)
		snapshot["modelSelection"], snapshot["providerInstanceId"], snapshot["updatedAt"] = model, model["instanceId"], ts
		changes = append(changes,
			threadChange{"thread.provider-switched", ts, snapshot, changeMeta(nil, nil, model["instanceId"], nil), snapshot},
			threadChange{"provider-thread.updated", ts, nextProvider, changeMeta(nil, nil, model["instanceId"], nextProvider["driver"]), nil},
		)
	}
	if handoff != nil {
		meta := changeMeta(run["id"], nil, run["providerInstanceId"], nil)
		changes = append(changes, threadChange{"context-handoff.updated", ts, handoff.record, meta, nil}, threadChange{"context-transfer.created", ts, handoff.transfer, meta, nil})
	}
	changes = append(changes,
		threadChange{"run.updated", ts, run, after, nil},
		threadChange{"run-attempt.created", ts, next.attempt, after, nil},
		threadChange{"node.updated", ts, next.node, after, nil},
		threadChange{"checkpoint-scope.created", ts, rootCheckpointScope(next.node, cwd, ts), after, nil},
	)
	if originalMessage["delegatedCompletion"] != nil {
		d := threadSettlement{tx: tx, thread: thread}
		if err := d.settleTaskDelivery(old["userMessageId"], ts, true); err != nil {
			return nil, err
		}
		changes = append(changes, d.changes...)
	}
	if handoff != nil {
		changes = append(changes, threadChange{"turn-item.updated", ts, handoff.item, after, nil})
	}
	intent := "steer"
	if c.op == queuePromote {
		intent = "promoted_queued_to_steer"
	}
	changes, err = c.appendSteeringMessage(tx, changes, run, msg, nextProvider, nil, intent, ts)
	if err != nil {
		return nil, err
	}
	c.steer.effect = object{"type": "provider-turn.restart", "runId": run["id"], "providerSessionId": provider["providerSessionId"], "providerThreadId": provider["id"], "providerTurnId": providerTurn["id"], "interruptedAttemptId": old["activeAttemptId"]}
	if handoff != nil {
		c.steer.effect["sessionTransition"] = object{"type": "detach"}
	} else if replacement != "" {
		c.steer.effect["sessionTransition"] = object{"type": "replace", "replacementProviderSessionId": replacement}
		if err := annotateRestartModel(tx, c.thread, model, changes[len(changes)-1].payload); err != nil {
			return nil, err
		}
	}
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
	// Finish outstanding reply writes before opening the settlement transaction.
	problem = t.stopReplyFlushes(problem)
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
	next, provider, err := queuedExecution(tx, thread, run)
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
	if run["providerInstanceId"] != t.run["providerInstanceId"] {
		t.native = rawString(asObject(provider["nativeThreadRef"]), "nativeId")
	}
	msg := msgs[0]
	t.prepared, t.run, t.selection = next, run, asObject(run["modelSelection"])
	t.providerTurn, t.startEffect = nil, effect
	t.replies = nil
	t.messageOrigin, t.messageContext, t.attachments = messageOrigin(msg), asObject(msg["context"]), arrayField(msg, "attachments")
	return rawString(msg, "text"), true, nil
}

// The divider compares against the latest run whose prompt or handoff the user can see.
func annotateRestartModel(tx *sql.Tx, thread string, model, item object) error {
	var raw string
	err := tx.QueryRow(`SELECT json_extract(r.payload_json,'$.modelSelection') FROM orchestration_v2_projection_runs r
 WHERE r.thread_id=? AND r.status NOT IN ('rolled_back','queued') AND (
 json_extract(r.payload_json,'$.contextHandoffId') IS NOT NULL OR EXISTS (
 SELECT 1 FROM orchestration_v2_projection_turn_items i WHERE i.thread_id=r.thread_id AND i.run_id=r.run_id AND i.type='user_message'
 AND json_extract(i.payload_json,'$.messageId')=json_extract(r.payload_json,'$.userMessageId')
 AND json_extract(i.payload_json,'$.messageId') NOT GLOB 'async-answer:*'
 AND NOT (json_extract(i.payload_json,'$.inputIntent') IS 'queued_turn' AND i.status='pending')
 AND (lower(trim(json_extract(i.payload_json,'$.text'),?))!='/compact' OR json_array_length(i.payload_json,'$.attachments')>0)))
 ORDER BY (r.completed_at IS NULL) DESC, julianday(r.completed_at) DESC,r.ordinal DESC LIMIT 1`, thread, jsWhitespace).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var from object
	if err := json.Unmarshal([]byte(raw), &from); err != nil {
		return err
	}
	if !reflect.DeepEqual(from, model) {
		item["modelSwitch"] = object{"from": from, "to": model}
	}
	return nil
}
