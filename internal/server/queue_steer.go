package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"time"

	"t3go/internal/codex"
)

const queuePromote = "queued-message.promote-to-steer"

type queuedSteer struct {
	server *Server
	effect object
}

func (c sidebarCommand) promoteQueue(tx *sql.Tx, thread, input object, ts string) ([]threadChange, string, error) {
	if thread["archivedAt"] != nil || thread["deletedAt"] != nil {
		return nil, "Thread " + c.thread + " is not active.", nil
	}
	runs, messages, err := readQueueRows(tx, c.thread)
	if err != nil {
		return nil, "", err
	}
	queuedID, targetID := rawString(input, "queuedRunId"), rawString(input, "targetRunId")
	queued := recordWithField(runs, "id", queuedID)
	if queued["status"] != "queued" {
		return nil, "Queued run " + queuedID + " is not queued.", nil
	}
	exec, _, err := queuedExecution(tx, c.thread, queued)
	if err != nil {
		return nil, "", err
	}
	msg := messages[rawString(queued, "userMessageId")]
	if exec.attempt == nil || exec.node == nil || msg == nil {
		return nil, "Queued run " + queuedID + " is missing message or execution state.", nil
	}
	if msg["delegatedCompletion"] != nil || msg["notification"] != nil {
		return nil, "Automatic completion deliveries cannot be promoted to Steer.", nil
	}
	target := recordWithField(runs, "id", targetID)
	targetMsg := messages[rawString(target, "userMessageId")]
	meta := changeMeta(queuedID, exec.node["id"], queued["providerInstanceId"], nil)
	compact := len(arrayField(targetMsg, "attachments")) == 0 && strings.EqualFold(strings.Trim(rawString(targetMsg, "text"), jsWhitespace), "/compact")
	if !compact {
		if queued["freshContext"] == true {
			return nil, "A message that starts a fresh session can't steer the current turn.", nil
		}
		if queued["outputSchema"] != nil {
			return nil, "A message that asks for a result can't steer the current turn.", nil
		}
	}
	text := strings.Trim(rawString(msg, "text"), jsWhitespace)
	if compact || len(arrayField(msg, "attachments")) == 0 && queuedSlashCommand.MatchString(text) {
		return c.steerQueuedCommand(tx, thread, queued, msg, target, targetMsg, runs, messages, meta, ts, compact)
	}
	if target == nil {
		return nil, "Target run " + targetID + " was not found.", nil
	}
	state, err := readSteerState(tx, c.thread, target)
	if err != nil {
		return nil, "", err
	}
	starting, stopping := state.starting, state.stopping
	if (starting && !stopping || target["status"] == "running") && jsLength(providerCitations(rawString(msg, "text"))) > 120000 {
		return nil, "Message exceeds 120,000 characters after expanding quotes. Shorten it and try again.", nil
	}
	if starting && !stopping {
		if c.mcp.forbidsParkedSteer() {
			return nil, "The current turn is not running yet. Try again once it is.", nil
		}
		queued["steerWhenReadyRunId"] = targetID
		return []threadChange{{"run.updated", ts, queued, meta, nil}}, "", nil
	}
	if signOutPrompt(targetMsg, "text") {
		return nil, "Wait for sign-out to finish before steering the thread.", nil
	}
	provider, detail, err := c.steerProvider(tx, thread, target, state)
	if err != nil || detail != "" {
		return nil, detail, err
	}
	model := queuedModel(thread, queued, msg)
	for _, p := range []object{queued, exec.attempt, exec.node} {
		p["status"], p["completedAt"] = "cancelled", ts
	}
	queued["queuePosition"] = nil
	changes := []threadChange{{"run.updated", ts, queued, meta, nil}, {"run-attempt.updated", ts, exec.attempt, meta, nil}, {"node.updated", ts, exec.node, meta, nil}}
	if model["instanceId"] != target["providerInstanceId"] {
		changes, err = c.restartChanges(tx, changes, thread, target, targetMsg, msg, model, provider, state.turn, ts)
		return changes, "", err
	}
	var after float64
	for _, r := range runs {
		after = max(after, queueNumber(r, "ordinal"))
	}
	changes, err = c.appendSteer(tx, changes, thread, target, msg, model, provider, state.turn["id"], after, "promoted_queued_to_steer", ts)
	return changes, "", err
}

type steerState struct {
	turn               object
	starting, stopping bool
}

func readSteerState(tx *sql.Tx, thread string, target object) (steerState, error) {
	var state steerState
	turns, err := storedObjects(tx, "OrchestrationV2ProviderTurnJson", "SELECT payload_json FROM orchestration_v2_projection_provider_turns WHERE thread_id=? AND run_attempt_id=? AND status='running' ORDER BY ordinal LIMIT 1", thread, target["activeAttemptId"])
	if err != nil {
		return state, err
	}
	if len(turns) > 0 {
		state.turn = turns[0]
	}
	state.starting = target["status"] == "preparing" || target["status"] == "starting" || target["status"] == "running" && state.turn == nil
	err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND run_id=? AND type='run_interrupt_request')", thread, target["id"]).Scan(&state.stopping)
	return state, err
}

func (c sidebarCommand) steerProvider(tx *sql.Tx, thread, target object, state steerState) (object, string, error) {
	targetID := rawString(target, "id")
	if target["rootNodeId"] == nil {
		return nil, "Target run " + targetID + " has no root node.", nil
	}
	if target["status"] != "running" {
		return nil, "Target run " + targetID + " is " + rawString(target, "status") + " and cannot be steered.", nil
	}
	if state.stopping {
		return nil, "Target run " + targetID + " is stopping and cannot be steered.", nil
	}
	active, provider, err := queuedExecution(tx, c.thread, target)
	if err != nil {
		return nil, "", err
	}
	if provider["providerSessionId"] == nil {
		id := target["providerThreadId"]
		name := "null"
		if id != nil {
			name = rawString(target, "providerThreadId")
		}
		return nil, "Provider thread " + name + " has no active provider session for steering.", nil
	}
	if state.turn == nil {
		return nil, "No running provider turn found for active run " + targetID + ".", nil
	}
	if c.steer.server.liveModelTarget(c.thread, target, provider) == nil {
		return nil, "Provider session " + rawString(provider, "providerSessionId") + " is not active.", nil
	}
	if err := c.permitSteeredAttempt(thread, active.attempt); err != nil {
		return nil, "", err
	}
	return provider, "", nil
}

func (c sidebarCommand) appendSteer(tx *sql.Tx, changes []threadChange, thread, target, msg, model, provider object, providerTurn any, after float64, intent, ts string) ([]threadChange, error) {
	changes = steeringSelection(changes, thread, model, ts)
	c.steer.effect = object{"type": "provider-turn.steer", "providerSessionId": provider["providerSessionId"], "providerThreadId": provider["id"], "providerTurnId": providerTurn, "messageId": msg["id"], "modelSelection": model, "steerFollowUpAfterRunOrdinal": after}
	return c.appendSteeringMessage(tx, changes, target, msg, provider, providerTurn, intent, ts)
}

func steeringSelection(changes []threadChange, thread, model object, ts string) []threadChange {
	if !reflect.DeepEqual(thread["modelSelection"], model) {
		thread["providerInstanceId"], thread["modelSelection"], thread["updatedAt"] = model["instanceId"], model, ts
		changes = append(changes, threadChange{"thread.model-selection-updated", ts, thread, changeMeta(nil, nil, model["instanceId"], nil), thread})
	}
	return changes
}

func (c sidebarCommand) appendSteeringMessage(tx *sql.Tx, changes []threadChange, target, msg, provider object, providerTurn any, intent, ts string) ([]threadChange, error) {
	msg = steeringMessage(msg, target, ts)
	item, err := queuedTurnItem(tx, c.thread, target, msg, provider["id"], ts)
	if err != nil {
		return nil, err
	}
	item["inputIntent"], item["providerTurnId"] = intent, providerTurn
	delete(item, "freshContext")
	steerMeta := changeMeta(target["id"], target["rootNodeId"], target["providerInstanceId"], nil)
	changes = append(changes, threadChange{"message.updated", ts, msg, steerMeta, nil}, threadChange{"turn-item.updated", ts, item, steerMeta, nil})
	return changes, nil
}

func (c sidebarCommand) steerQueuedCommand(tx *sql.Tx, thread, queued, msg, target, targetMsg object, runs []object, messages map[string]object, meta object, ts string, compact bool) ([]threadChange, string, error) {
	queuedID := rawString(queued, "id")
	_, waiting := latestAndQueuedRuns(runs)
	queued["queuePosition"] = 1
	changes := []threadChange{{"run.updated", ts, queued, meta, nil}}
	position := 1
	for _, r := range queueDeliveryOrder(waiting, messages) {
		if r["id"] == queuedID || messages[rawString(r, "userMessageId")]["delegatedCompletion"] != nil {
			continue
		}
		position++
		if r["queuePosition"] != float64(position) {
			r["queuePosition"] = position
			changes = append(changes, threadChange{"run.updated", ts, r, changeMeta(r["id"], r["rootNodeId"], r["providerInstanceId"], nil), nil})
		}
	}
	reason := ""
	if compact {
		reason = "Skipped compaction to send a queued message"
	} else if goal := queuedGoalCommand.FindStringSubmatch(strings.Trim(rawString(msg, "text"), jsWhitespace)); goal != nil && !signOutPrompt(targetMsg, "text") && len(arrayField(msg, "attachments")) == 0 {
		model := queuedModel(thread, queued, msg)
		if cause, detail := c.validateQueuePrompt(c.steer.server, strings.Trim(rawString(msg, "text"), jsWhitespace), nil, model, nil); cause != nil {
			return nil, "", c.failure(cause, detail)
		} else if detail != "" {
			return nil, detail, nil
		}
		if model["instanceId"] == "codex" || model["instanceId"] == "claudeAgent" {
			switch strings.ToLower(strings.Trim(goal[1], jsWhitespace)) {
			case "", "edit":
			case "clear", "pause":
				_, provider, err := queuedExecution(tx, c.thread, target)
				if err != nil {
					return nil, "", err
				}
				if asObject(provider["goal"])["status"] == "active" {
					reason = "Stopped to apply /goal"
				}
			default:
				reason = "Stopped to apply /goal"
			}
		}
	}
	if reason != "" && activeRun(target) {
		id := rawString(target, "id")
		var stopping bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND run_id=? AND type='run_interrupt_request')", c.thread, id).Scan(&stopping); err != nil {
			return nil, "", err
		}
		if !stopping {
			stop := c
			stop.op = "run.interrupt"
			if c.mcp != nil {
				active, _, err := queuedExecution(tx, c.thread, target)
				if err != nil {
					return nil, "", err
				}
				if err := c.permitSteeredAttempt(thread, active.attempt); err != nil {
					return changes, "", nil
				}
			}
			candidate := *c.control
			stop.control = &candidate
			more, reason, err := stop.stopQueue(tx, thread, object{"runId": id, "reason": reason}, ts)
			if reason == "" && err == nil {
				*c.control = candidate
				changes = append(changes, more...)
			}
		}
	}
	return changes, "", nil
}

func (c sidebarCommand) permitSteeredAttempt(thread, attempt object) error {
	if c.mcp != nil {
		modes := asObject(attempt["startedModes"])
		if modes == nil {
			modes = object{"runtimeMode": "full-access", "interactionMode": "default"}
		}
		if err := c.mcp.permit(object{"id": thread["id"], "runtimeMode": modes["runtimeMode"], "interactionMode": modes["interactionMode"], "linkOrigin": thread["linkOrigin"]}, true); err != nil {
			return err
		}
	}
	return nil
}

func steeringMessage(message, run object, ts string) object {
	m := object{"threadId": run["threadId"], "runId": run["id"], "nodeId": run["rootNodeId"], "role": "user", "streaming": false, "createdAt": ts, "updatedAt": ts}
	for _, k := range strings.Fields("id createdBy creationSource text attachments context scheduledTaskId senderThreadId linkedSender idleCompaction delegatedCompletion") {
		if val, ok := message[k]; ok {
			m[k] = val
		}
	}
	return m
}

func (s *Server) deliverQueuedSteer(effect, thread string, req object) error {
	ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
	defer cancel()
	tx, err := s.exportReaders.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	msgs, err := storedObjects(tx, "OrchestrationV2ConversationMessageJson", "SELECT payload_json FROM orchestration_v2_projection_messages WHERE thread_id=? AND message_id=?", thread, req["messageId"])
	if err != nil {
		return err
	}
	run, provider, err := runningModelTarget(tx, thread)
	if err != nil {
		return err
	}
	session := s.liveModelTarget(thread, run, provider)
	if len(msgs) == 0 || session == nil || msgs[0]["runId"] != run["id"] || req["providerSessionId"] != provider["providerSessionId"] || req["providerThreadId"] != provider["id"] || req["providerTurnId"] != "provider-turn:provider:codex:native-turn:"+launchIDPart(session.turn) {
		return errors.New("The provider turn ended before the steering message was delivered.")
	}
	notes := session.modelContext.unsent(s.codexAppNotes(tx, thread))
	if err = tx.Commit(); err != nil {
		return err
	}
	msg := msgs[0]
	prompt := withMessageSender(msg, projectMessageContext(rawString(msg, "text"), asObject(msg["context"])))
	input, err := s.codexInput(prompt, arrayField(msg, "attachments"))
	if err != nil {
		return err
	}
	if tier := codexServiceTier(asObject(req["modelSelection"])); tier != "" {
		if err = session.client.Control(ctx, "thread/settings/update", object{"threadId": session.native, "serviceTier": tier}); err != nil {
			return err
		}
	}
	// turn/steer cannot carry additionalContext. Keep new app notes in user input.
	steer := make([]object, 0, len(notes)+len(input))
	for _, note := range notes {
		steer = append(steer, object{"type": "text", "text": codexContextText(note.key, note.entry())})
	}
	params := object{"threadId": session.native, "expectedTurnId": session.turn, "input": append(steer, input...)}
	err = session.client.ControlWithAck(ctx, "turn/steer", params, func() { session.modelContext.acknowledge(notes) })
	if err == nil && msg["delegatedCompletion"] != nil {
		_, err = s.changeThreadSidebar(object{"type": "notification.delivery.accept", "commandId": "command:mailbox-accepted:" + effect, "threadId": thread, "messageId": msg["id"]})
	}
	return err
}

// Re-read the recorded target after an error: the provider can complete it while
// turn/steer is in flight. Other errors on a running turn retain outbox retry behavior.
func (s *Server) executeSteerEffect(id, thread string, req object) error {
	err := s.deliverQueuedSteer(id, thread, req)
	if err == nil || s.ctx.Err() != nil {
		return err
	}
	messages, readErr := storedObjects(s.exportReaders, "OrchestrationV2ConversationMessageJson", `SELECT m.payload_json
        FROM orchestration_v2_projection_messages m
        JOIN orchestration_v2_projection_provider_turns t ON t.thread_id=m.thread_id AND t.provider_turn_id=?3
        JOIN orchestration_v2_projection_provider_threads p ON p.provider_thread_id=t.provider_thread_id
        WHERE m.thread_id=?1 AND m.message_id=?2 AND t.provider_thread_id=?4 AND p.provider_session_id=?5 AND t.status='completed'`,
		thread, req["messageId"], req["providerTurnId"], req["providerThreadId"], req["providerSessionId"])
	if readErr != nil {
		return readErr
	}
	if len(messages) == 0 {
		var rpc *codex.RequestError
		if errors.As(err, &rpc) {
			return fmt.Errorf(
				"OrchestrationEffectExecutionError: {\n"+
					"  [cause]: ProviderTurnControlError: {\n"+
					"    [cause]: ProviderAdapterSteerRunError: Failed to steer active run %s on codex provider thread %s. {\n"+
					"      [cause]: CodexAppServerRequestError: %s {\n"+
					"        [cause]: Error: %w\n"+
					"      }\n"+
					"    }\n"+
					"  }\n"+
					"}", req["providerTurnId"], req["providerThreadId"], rpc.Message, rpc)
		}
		return err
	}
	msg := messages[0]
	mode := "start_immediately"
	if msg["notification"] != nil || msg["delegatedCompletion"] != nil {
		mode = "queue_after_active"
	}
	cmd := steerFollowUp(thread, "command:steer-follow-up:"+id, mode, msg)
	if after, ok := req["steerFollowUpAfterRunOrdinal"]; ok {
		cmd["steerFollowUpAfterRunOrdinal"] = after
	}
	_, err = s.beginTurn(cmd)
	return err
}

func steerFollowUp(thread, command, mode string, msg object) object {
	cmd := object{"type": "message.dispatch", "threadId": thread, "commandId": command, "messageId": msg["id"], "dispatchMode": object{"type": mode}}
	for _, key := range strings.Fields("text context attachments createdBy creationSource scheduledTaskId senderThreadId linkedSender delegatedCompletion notification") {
		if v, ok := msg[key]; ok {
			cmd[key] = v
		}
	}
	return cmd
}

func (t *turn) deliverParkedSteers() {
	thread := rawString(t.thread, "id")
	// Keep an intervening edit from revoking a parked message after it was selected.
	lock := t.s.lockQueue(thread)
	defer lock.Unlock()
	runs, err := storedObjects(t.s.exportReaders, "OrchestrationV2RunJson", `SELECT payload_json FROM orchestration_v2_projection_runs WHERE thread_id=? AND status='queued' AND json_extract(payload_json,'$.steerWhenReadyRunId')=? ORDER BY coalesce(json_extract(payload_json,'$.queuePosition'),ordinal),ordinal`, thread, t.id)
	if err != nil {
		if t.s.ctx.Err() == nil {
			fmt.Fprintln(os.Stderr, "read deferred steering messages:", err)
		}
		return
	}
	for _, r := range runs {
		cmd := object{"type": queuePromote, "commandId": fmt.Sprintf("command:deferred-steer:%s:%s:%s", r["id"], t.id, t.providerTurn["runAttemptId"]), "threadId": thread, "queuedRunId": r["id"], "targetRunId": t.id}
		if _, err := t.s.applySidebarCommand(t.s.prepareSidebarCommand(cmd, nil), cmd); err != nil && t.s.ctx.Err() == nil {
			fmt.Fprintln(os.Stderr, "deliver queued steering message:", err)
		}
	}
}

func (q queuedSubmission) steerNeedsSeparateTurn(restart bool) bool {
	in := q.input
	text := strings.Trim(rawString(in, "text"), jsWhitespace)
	if q.targetFinished || in["freshContext"] == true || in["outputSchema"] != nil {
		return true
	}
	if restart {
		return false
	}
	if len(arrayField(in, "attachments")) == 0 && queuedSlashCommand.MatchString(text) {
		return true
	}
	if len(arrayField(q.targetMessage, "attachments")) == 0 {
		switch strings.ToLower(strings.Trim(rawString(q.targetMessage, "text"), jsWhitespace)) {
		case "/compact", "/logout":
			return true
		}
	}
	return false
}

func (q *queuedSubmission) planDirectSteer(s *Server, tx *sql.Tx, ts string) (bool, []threadChange, error) {
	in := q.input
	automatic := in["deliveryIntent"] == "auto"
	mailbox := asObject(in["delegatedCompletion"])
	if mailbox != nil {
		if in["steerFollowUpOfRunId"] != nil || q.target["status"] != "running" {
			return false, nil, nil
		}
		err := tx.QueryRow(`SELECT NOT EXISTS(SELECT 1 FROM json_each(?1) ids WHERE NOT EXISTS(SELECT 1 FROM orchestration_v2_projection_subagents a
 WHERE a.thread_id=?2 AND a.subagent_id=ids.value AND json_extract(a.payload_json,'$.completionWake')='always'))
 AND EXISTS(SELECT 1 FROM orchestration_v2_projection_provider_threads p JOIN orchestration_v2_projection_provider_sessions s ON s.provider_session_id=p.provider_session_id
 WHERE p.thread_id=?2 AND p.provider_thread_id=?3 AND json_extract(s.payload_json,'$.capabilities.turns.supportsActiveSteering')=1
 AND json_extract(s.payload_json,'$.capabilities.turns.activeSteeringInterruptsTools') IS NOT 1)`, jsonValue(mailbox["taskIds"]), q.thread, q.target["providerThreadId"]).Scan(&automatic)
		if err != nil || !automatic {
			return false, nil, err
		}
	}
	restart := in["deliveryIntent"] == "restart" || in["deliveryIntent"] == nil && asObject(in["dispatchMode"])["type"] == "restart_active"
	if !restart && !automatic && in["deliveryIntent"] != "steer" && asObject(in["dispatchMode"])["type"] != "steer_active" {
		return false, nil, nil
	}
	if q.waitsForSender || q.steerNeedsSeparateTurn(restart) {
		return false, nil, nil
	}
	target := q.target
	if target == nil {
		return true, nil, q.rejectSend("Target run " + rawString(asObject(in["dispatchMode"]), "targetRunId") + " was not found.")
	}
	id := rawString(target, "id")
	state, err := readSteerState(tx, q.thread, target)
	if err != nil {
		return true, nil, err
	}
	if restart && state.stopping {
		return false, nil, nil
	}
	if restart && len(arrayField(q.targetMessage, "attachments")) == 0 {
		switch strings.ToLower(strings.Trim(rawString(q.targetMessage, "text"), jsWhitespace)) {
		case "/compact":
			return true, nil, q.rejectSend("Wait for context compaction to finish before steering the thread.")
		case "/logout":
			return true, nil, q.rejectSend("Wait for sign-out to finish before steering the thread.")
		}
	}
	if automatic && (state.stopping || state.turn == nil || asObject(state.turn["nativeTurnRef"])["driver"] != "codex") {
		return false, nil, nil
	}
	if jsLength(providerCitations(rawString(in, "text"))) > 120000 {
		return true, nil, q.rejectSend("Message exceeds 120,000 characters after expanding quotes. Shorten it and try again.")
	}
	if !restart && state.starting && !state.stopping {
		q.parked = id
		return false, nil, nil
	}
	q.steer = &queuedSteer{server: s}
	provider, detail, err := q.steerProvider(tx, q.shell, target, state)
	if err != nil {
		return true, nil, err
	}
	if detail != "" {
		if mailbox != nil {
			q.steer = nil
			return false, nil, nil
		}
		return true, nil, q.rejectSend(detail)
	}
	model := asObject(in["modelSelection"])
	if model == nil {
		model = asObject(q.shell["modelSelection"])
	}
	if mailbox != nil {
		model = asObject(target["modelSelection"])
	}
	if restart || model["instanceId"] != target["providerInstanceId"] {
		changes := messageThreadChanges(q.shell, in, ts)
		changes, err := q.restartChanges(tx, changes, q.shell, target, q.targetMessage, q.message(target, ts), model, provider, state.turn, ts)
		return true, changes, err
	}
	changes := messageThreadChanges(q.shell, in, ts)
	changes, err = q.appendSteer(tx, changes, q.shell, target, q.message(target, ts), model, provider, state.turn["id"], float64(q.ordinal-1), "steer", ts)
	return true, changes, err
}
