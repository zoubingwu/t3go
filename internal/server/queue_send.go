package server

import (
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"
)

type queuedSubmission struct {
	sidebarCommand
	input, shell, behind, model       object
	queued                            []object
	source, target                    object
	targetMessage                     object
	targetFinished, waitsForSender    bool
	parked                            string
	ordinal                           int
	position                          float64
	worktreePending, missingWorkspace bool
	serverNotice                      bool
}

func (s *Server) enqueueMessage(tx *sql.Tx, input object, owner sidebarCommand, preceding []threadChange) (object, bool, error) {
	mode := rawString(asObject(input["dispatchMode"]), "type")
	if mode != "queue_after_active" && mode != "start_immediately" && mode != "steer_active" && mode != "restart_active" {
		return nil, false, nil
	}
	q := queuedSubmission{sidebarCommand: owner, input: input}
	loaded, err := q.load(tx)
	if err != nil || !loaded {
		return nil, false, err
	}
	if choice := asObject(input["modelSelection"]); choice != nil && !s.launchProviderEnabled(rawString(q.shell, "projectId"), rawString(choice, "instanceId")) {
		detail := fmt.Sprintf("Provider instance %q is disabled for project %s.", choice["instanceId"], q.shell["projectId"])
		return nil, true, q.failure(namedCause("ThreadManagementProviderInstanceDisabledError", detail, nil), detail)
	}
	ts := now()
	seq, err := threadSequence(tx, q.thread)
	if err != nil {
		return nil, true, err
	}
	guest, detail := planGuestSend(q.shell, input, ts)
	if detail != "" {
		result, err := q.reject(tx, ts, seq, q.dispatchCause(detail), detail)
		return result, true, err
	}
	changes, err := q.plan(s, tx, ts)
	if err != nil {
		var rejection *rpcFailure
		if errors.As(err, &rejection) {
			result, err := q.reject(tx, ts, seq, asObject(rejection.value["cause"]), rawString(rejection.value, "detail"))
			return result, true, err
		}
		return nil, true, err
	}
	if guest != nil {
		changes = append([]threadChange{*guest}, changes...)
	}
	changes, parent, err := q.withFollowup(tx, changes, ts)
	if err != nil {
		return nil, true, err
	}
	if err := q.checkPlannedModes(tx, s.policy, changes); err != nil {
		return nil, true, err
	}
	result, err := q.commitChanges(tx, append(preceding, changes...), ts, seq)
	if err == nil && parent != "" {
		s.signalStream("thread/"+parent, false)
	}
	if err == nil && q.steer != nil {
		s.wakeEffects()
	}
	return result, true, err
}

func (q queuedSubmission) withFollowup(tx *sql.Tx, changes []threadChange, ts string) ([]threadChange, string, error) {
	parent := followupParent(q.shell, q.input)
	if parent == "" {
		return changes, "", nil
	}
	var run object
	for _, change := range changes {
		switch change.kind {
		case "run.created", "run.updated":
			if change.payload["userMessageId"] == q.input["messageId"] {
				run = change.payload
			}
		case "run-attempt.created":
			if run != nil && change.payload["runId"] == run["id"] {
				follow, err := followupChanges(tx, parent, q.shell, q.input, run, ts)
				if err != nil {
					return nil, "", err
				}
				if len(follow) > 0 {
					return append(changes, follow...), parent, nil
				}
			}
		}
	}
	return changes, "", nil
}

func (q *queuedSubmission) load(tx *sql.Tx) (bool, error) {
	id := q.thread
	mode := asObject(q.input["dispatchMode"])
	explicitTarget := (mode["type"] == "steer_active" || mode["type"] == "restart_active") && q.input["deliveryIntent"] == nil
	thread := q.shell
	if thread == nil {
		var candidate bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_runs WHERE thread_id=?1 AND (status IN ('preparing','starting','running','waiting') OR (status IN ('failed','interrupted') AND json_extract(payload_json,'$.workspacePreparation.type')='worktree' AND json_extract(payload_json,'$.startedAt') IS NULL))) OR EXISTS(SELECT 1 FROM orchestration_v2_effect_outbox WHERE thread_id=?1 AND effect_type='checkpoint.capture' AND status IN ('pending','running'))`, id).Scan(&candidate); err != nil || !candidate && !explicitTarget && q.input["steerFollowUpOfRunId"] == nil {
			return false, err
		}
		var err error
		thread, err = threadRow(tx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
	runs, msgs, err := queueInputs(tx, id)
	if err != nil {
		return false, err
	}
	q.shell = thread
	last, _ := latestAndQueuedRuns(runs)
	for _, run := range runs {
		q.ordinal = max(q.ordinal, int(queueNumber(run, "ordinal")))
		switch run["status"] {
		case "preparing", "starting", "running", "waiting":
			if q.behind == nil {
				q.behind = run
			}
		case "queued":
			if q.input["deliveryIntent"] == "auto" && q.input["createdBy"] == "agent" && run["queueHeld"] != true && run["explicitQueue"] != true {
				earlier := msgs[rawString(run, "userMessageId")]
				if earlier["createdBy"] == "agent" && earlier["senderThreadId"] == q.input["senderThreadId"] {
					q.waitsForSender = true
				}
			}
			q.queued = append(q.queued, run)
			q.position = max(q.position, queueNumber(run, "queuePosition"))
			continue
		case "cancelled":
			if run["startedAt"] == nil {
				continue
			}
		}
		if pendingWorkspace(thread, run) {
			q.worktreePending = true
		}
	}
	if q.behind == nil && pendingWorkspace(thread, last) {
		q.behind = last
		q.missingWorkspace = true
	}
	q.source = recordWithField(runs, "id", q.input["steerFollowUpOfRunId"])
	if q.behind == nil {
		q.behind = q.source
	}
	q.target = q.behind
	if explicitTarget {
		q.target = recordWithField(runs, "id", mode["targetRunId"])
		// A browser can submit against the previous turn before receiving its completion.
		if q.target != nil {
			err = tx.QueryRow(`SELECT status='completed' OR (status IN ('running','waiting') AND COALESCE((
              SELECT status='completed' OR (?5 AND status NOT IN ('pending','running')) FROM orchestration_v2_projection_provider_turns WHERE thread_id=?1 AND run_attempt_id=?3 AND node_id=?4 ORDER BY ordinal DESC LIMIT 1
            ),0)) FROM orchestration_v2_projection_runs WHERE thread_id=?1 AND run_id=?2`, id, q.target["id"], q.target["activeAttemptId"], q.target["rootNodeId"], mode["type"] == "restart_active").Scan(&q.targetFinished)
			if err != nil {
				return false, err
			}
		}
	}
	if explicitTarget && mode["type"] == "restart_active" && q.target != nil && (!activeRun(q.target) || q.target["status"] == "queued") {
		q.targetFinished = true
	}
	q.targetMessage = msgs[rawString(q.target, "userMessageId")]
	if q.continuation == nil && q.input["steerFollowUpOfRunId"] == nil && q.behind == nil && (!explicitTarget || q.steerNeedsSeparateTurn(mode["type"] == "restart_active")) {
		return false, nil
	}
	q.ordinal++
	q.position++
	q.model = asObject(q.input["modelSelection"])
	if q.model == nil {
		q.model = asObject(thread["modelSelection"])
		if q.startsImmediately() {
			return true, nil
		}
		for _, r := range queueDeliveryOrder(slices.Clone(q.queued), msgs) {
			m := msgs[rawString(r, "userMessageId")]
			if (q.source == nil || q.behind["id"] != q.source["id"]) && !followsThreadModel(m) {
				q.model = asObject(r["modelSelection"])
			}
		}
	}
	return true, nil
}

func (q *queuedSubmission) startsImmediately() bool {
	return q.continuation != nil && q.behind == nil
}

func pendingWorkspace(thread, run object) bool {
	return thread["worktreePath"] == nil && (run["status"] == "failed" || run["status"] == "interrupted") && run["startedAt"] == nil && asObject(run["workspacePreparation"])["type"] == "worktree"
}

func (q queuedSubmission) rejectSend(detail string) error {
	return q.failure(q.dispatchCause(detail), detail)
}

func (q *queuedSubmission) plan(s *Server, tx *sql.Tx, ts string) ([]threadChange, error) {
	in := q.input
	if source := in["steerFollowUpOfRunId"]; source != nil {
		var current bool
		err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_messages WHERE thread_id=?1 AND run_id=?2 AND message_id=?3)
 AND NOT EXISTS(SELECT 1 FROM orchestration_v2_projection_turn_items WHERE thread_id=?1 AND run_id=?2 AND type='run_interrupt_request')`, q.thread, source, in["messageId"]).Scan(&current)
		if err != nil {
			return nil, err
		}
		if !current || q.source == nil || asObject(in["dispatchMode"])["type"] != "queue_after_active" || q.shell["archivedAt"] != nil || q.shell["deletedAt"] != nil {
			return []threadChange{{"thread.metadata-updated", ts, q.shell, changeMeta(nil, nil, nil, nil), q.shell}}, nil
		}
	}
	if in["notification"] != nil && !q.serverNotice {
		return nil, q.rejectSend("Notifications must be server- or provider-created queued messages.")
	}

	if cause, detail := q.validateQueuePrompt(s, strings.Trim(rawString(in, "text"), jsWhitespace), arrayField(in, "attachments"), q.model, in); cause != nil {
		return nil, q.failure(cause, detail)
	} else if detail != "" {
		return nil, q.rejectSend(detail)
	}
	plan, err := q.sourcePlan(tx)
	if err != nil {
		return nil, err
	}
	if handled, changes, err := q.planDirectSteer(s, tx, ts); handled || err != nil {
		return changes, err
	}
	var merging bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_context_transfers WHERE target_thread_id=? AND type='merge_back' AND status='pending')", q.shell["id"]).Scan(&merging); err != nil {
		return nil, err
	}
	if merging {
		return nil, q.rejectSend("Thread " + q.thread + " has a pending merge-back transfer; queued merge-back consumption is not implemented yet.")
	}
	pt, err := q.providerThread(tx)
	if err != nil {
		return nil, err
	}
	instance := rawString(q.model, "instanceId")
	var cwd string
	withScope := q.behind["status"] != "preparing" && !q.missingWorkspace
	if withScope {
		cwd, err = turnWorkspace(tx, q.shell)
		if errors.Is(err, sql.ErrNoRows) {
			detail := "Project not found."
			return nil, q.failure(q.dispatchCause(object{"name": "RuntimePolicyResolveError", "message": fmt.Sprintf("Failed to resolve runtime policy for provider instance %s in project %s.", instance, q.shell["projectId"]), "cause": detail}), detail)
		}
		if err != nil {
			return nil, err
		}
	}
	changes := messageThreadChanges(q.shell, in, ts)
	held := q.missingWorkspace || q.source["status"] == "cancelled"
	for _, r := range q.queued {
		if r["queueHeld"] != true {
			continue
		}
		if q.worktreePending || !isQueueReleaseInput(in) {
			held = true
			continue
		}
		changes = append(changes, releaseQueuedRun(r, ts))
	}
	id := q.thread
	rid := fmt.Sprintf("run:thread:%s:ordinal:%d", launchIDPart(id), q.ordinal)
	if pt == nil {
		driver := instance
		raw, _ := s.runtimeSettings()
		if d := rawString(asObject(asObject(raw["providerInstances"])[instance]), "driver"); d != "" {
			driver = d
		}
		pt = object{"id": "provider-thread:provider:" + launchIDPart(driver) + ":native-thread:" + launchIDPart("pending:"+rid), "driver": driver, "providerInstanceId": instance, "providerSessionId": nil, "appThreadId": id, "ownerNodeId": nil, "nativeThreadRef": nil, "nativeConversationHeadRef": nil, "status": "not_loaded", "firstRunOrdinal": nil, "lastRunOrdinal": nil, "handoffIds": []any{}, "forkedFrom": nil, "createdAt": ts, "updatedAt": ts}
		if !q.startsImmediately() {
			changes = append(changes, threadChange{"provider-thread.updated", ts, pt, changeMeta(nil, nil, instance, nil), nil})
		}
	}
	if q.startsImmediately() {
		if pt["providerSessionId"] == nil {
			pt["providerSessionId"] = newProviderSessionID(rawString(pt, "driver"), instance, id)
		}
		if pt["firstRunOrdinal"] == nil {
			pt["firstRunOrdinal"] = q.ordinal
		}
		pt["lastRunOrdinal"], pt["updatedAt"] = q.ordinal, ts
		changes = append(changes, threadChange{"provider-thread.updated", ts, pt, changeMeta(nil, nil, instance, pt["driver"]), nil})
	}
	shifted, err := q.placeSteerFollowUp(tx, ts)
	if err != nil {
		return nil, err
	}
	run := q.newRun(rid, pt, held, ts)
	if q.startsImmediately() {
		delete(run, "queueHeld")
		run["status"], run["queuePosition"] = "starting", nil
		q.continuation.start = run
	}
	root := run["rootNodeId"]
	execution := newPendingExecution(run)
	meta := changeMeta(rid, root, instance, nil)
	add := func(kind string, value object) { changes = append(changes, threadChange{kind, ts, value, meta, nil}) }
	add("run.created", run)
	changes = append(changes, shifted...)
	if plan != nil {
		plan["status"] = "completed"
		changes = append(changes, threadChange{"plan.updated", ts, plan, changeMeta(plan["runId"], plan["nodeId"], nil, nil), nil})
	}
	add("run-attempt.created", execution.attempt)
	if withScope {
		execution.node["checkpointScopeId"] = "checkpoint-scope:thread:" + launchIDPart(id) + ":name:root"
	}
	add("node.updated", execution.node)
	if withScope {
		add("checkpoint-scope.created", rootCheckpointScope(execution.node, cwd, ts))
	}
	msg := q.message(run, ts)
	add("message.updated", msg)
	if q.startsImmediately() {
		delete(msg, "followsThreadSelection")
		item, err := queuedTurnItem(tx, id, run, msg, pt["id"], ts)
		if err != nil {
			return nil, err
		}
		item["inputIntent"] = "turn_start"
		add("turn-item.updated", item)
		return changes, nil
	}
	items, err := storedObjects(tx, "OrchestrationV2TurnItemJson", "SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND type='user_message' AND json_extract(payload_json,'$.messageId')=? ORDER BY ordinal LIMIT 1", id, in["messageId"])
	if err != nil {
		return nil, err
	}
	if len(items) > 0 {
		p := items[0]
		p["runId"], p["nodeId"], p["providerThreadId"], p["providerTurnId"] = rid, root, pt["id"], nil
		p["inputIntent"], p["status"], p["startedAt"], p["completedAt"], p["updatedAt"] = "queued_turn", "pending", nil, nil, ts
		add("turn-item.updated", p)
	}
	return changes, nil
}

// A late delivery keeps its place behind older queued work and earlier
// steering messages, even if those messages acquired new run ordinals.
func (q *queuedSubmission) placeSteerFollowUp(tx *sql.Tx, ts string) ([]threadChange, error) {
	after, ok := q.input["steerFollowUpAfterRunOrdinal"].(float64)
	if !ok || len(q.queued) == 0 {
		return nil, nil
	}
	err := tx.QueryRow(`SELECT coalesce(max(coalesce(json_extract(r.payload_json,'$.queuePosition'),r.ordinal)),0)+1
        FROM orchestration_v2_projection_runs r WHERE r.thread_id=?1 AND r.status='queued'
        AND (r.ordinal<=?2 OR json_extract(r.payload_json,'$.userMessageId') IN (
          SELECT json_extract(i.payload_json,'$.messageId') FROM orchestration_v2_projection_turn_items i
          WHERE i.thread_id=?1 AND i.type='user_message' AND i.ordinal < (
            SELECT ordinal FROM orchestration_v2_projection_turn_items WHERE thread_id=?1 AND type='user_message'
            AND json_extract(payload_json,'$.messageId')=?3 LIMIT 1)))`, q.thread, after, q.input["messageId"]).Scan(&q.position)
	if err != nil {
		return nil, err
	}
	var shifted []threadChange
	for _, r := range q.queued {
		pos := queueNumber(r, "queuePosition")
		if pos >= q.position {
			updated := maps.Clone(r)
			updated["queuePosition"] = pos + 1
			shifted = append(shifted, threadChange{"run.updated", ts, updated, changeMeta(r["id"], nil, r["providerInstanceId"], nil), nil})
		}
	}
	return shifted, nil
}

func (q queuedSubmission) providerThread(tx *sql.Tx) (object, error) {
	providers, err := storedObjects(tx, "OrchestrationV2ProviderThreadJson", "SELECT payload_json FROM orchestration_v2_projection_provider_threads WHERE thread_id=? ORDER BY coalesce(last_run_ordinal,0) DESC,updated_at DESC,provider_thread_id", q.shell["id"])
	if err != nil {
		return nil, err
	}
	active := recordWithField(providers, "id", q.shell["activeProviderThreadId"])
	if active == nil {
		active = recordWithField(providers, "id", q.behind["providerThreadId"])
	}
	if active == nil && !q.startsImmediately() {
		return nil, q.rejectSend("Active run " + rawString(q.behind, "id") + " has no provider thread for queued dispatch.")
	}
	instance := rawString(q.model, "instanceId")
	pt := active
	if active["providerInstanceId"] != instance {
		pt = nil
		for _, p := range providers {
			if p["providerInstanceId"] == instance && p["ownerNodeId"] == nil {
				pt = p
				break
			}
		}
	}
	if q.input["freshContext"] == true {
		pt = nil
	}
	if session := pt["providerSessionId"]; session != nil && !q.startsImmediately() {
		sessions, err := storedObjects(tx, "OrchestrationV2ProviderSessionJson", `SELECT payload_json FROM orchestration_v2_projection_provider_sessions s WHERE provider_session_id=? AND EXISTS (SELECT 1 FROM orchestration_v2_projection_provider_session_bindings b WHERE b.thread_id=? AND b.provider_session_id=s.provider_session_id)`, session, q.thread)
		if err != nil {
			return nil, err
		}
		if len(sessions) > 0 && asObject(asObject(sessions[0]["capabilities"])["turns"])["supportsQueuedMessages"] != true {
			detail := fmt.Sprintf("%s cannot satisfy queued_messages for command %s: providerInstanceId does not support app-owned queued turns", instance, q.id)
			return nil, q.failure(q.dispatchCause(namedCause("CommandPolicyCapabilityUnsupportedError", detail, nil)), queueProviderName(instance)+" cannot queue messages behind an active run.")
		}
	}
	return pt, nil
}

func (q queuedSubmission) newRun(rid string, pt object, held bool, ts string) object {
	id, in, instance := q.thread, q.input, rawString(q.model, "instanceId")
	root := "node:run:" + launchIDPart(rid) + ":root"
	run := object{"id": rid, "threadId": id, "ordinal": q.ordinal, "providerInstanceId": instance, "modelSelection": q.model, "providerThreadId": pt["id"], "userMessageId": in["messageId"], "rootNodeId": root, "activeAttemptId": "run-attempt:run:" + launchIDPart(rid) + ":attempt:1", "status": "queued", "queuePosition": q.position, "requestedAt": ts, "startedAt": nil, "completedAt": nil, "checkpointId": nil, "contextHandoffId": nil}
	if q.parked != "" {
		run["steerWhenReadyRunId"] = q.parked
	}
	if held {
		run["queueHeld"] = true
	}
	for _, key := range []string{"explicitQueue", "freshContext"} {
		if in[key] == true {
			run[key] = true
		}
	}
	for _, key := range []string{"sourcePlanRef", "outputSchema"} {
		if in[key] != nil {
			run[key] = in[key]
		}
	}
	return run
}

func (q queuedSubmission) message(run object, ts string) object {
	in := q.input
	msg := object{"createdBy": in["createdBy"], "creationSource": in["creationSource"], "id": in["messageId"], "threadId": q.thread, "runId": run["id"], "nodeId": run["rootNodeId"], "role": "user", "text": in["text"], "attachments": in["attachments"], "streaming": false, "createdAt": ts, "updatedAt": ts}
	for _, key := range []string{"scheduledTaskId", "senderThreadId", "linkedSender", "idleCompaction", "context", "delegatedCompletion", "notification"} {
		if in[key] != nil {
			msg[key] = in[key]
		}
	}
	if in["modelSelection"] == nil {
		msg["followsThreadSelection"] = true
	}
	return msg
}

func (q queuedSubmission) sourcePlan(tx *sql.Tx) (object, error) {
	ref := asObject(q.input["sourcePlanRef"])
	if ref == nil {
		return nil, nil
	}
	id, planID := rawString(ref, "threadId"), rawString(ref, "planId")
	source, err := threadRow(tx, id)
	if errors.Is(err, sql.ErrNoRows) {
		detail := "No orchestration projection exists for thread " + id + "."
		return nil, q.failure(namedCause("OrchestratorProjectionError", "Failed to load orchestration projection for thread "+id+".", namedCause("ProjectionStoreThreadNotFoundError", detail, nil)), detail)
	}
	if err != nil {
		return nil, err
	}
	plans, err := storedObjects(tx, "OrchestrationV2PlanArtifact", "SELECT payload_json FROM orchestration_v2_projection_plans WHERE thread_id=? AND plan_id=?", id, planID)
	if err != nil {
		return nil, err
	}
	if len(plans) == 0 || plans[0]["kind"] != "proposed_plan" {
		return nil, q.rejectSend(fmt.Sprintf("Proposed plan %s does not exist on thread %s.", planID, id))
	}
	if source["projectId"] != q.shell["projectId"] {
		return nil, q.rejectSend("Proposed plan " + planID + " belongs to a different project.")
	}
	if plans[0]["status"] != "active" {
		return nil, q.rejectSend("Proposed plan " + planID + " is not active.")
	}
	return plans[0], nil
}

func queueProviderName(instance string) string {
	switch instance {
	case "fx":
		return "fx"
	case "muse":
		return "Muse Code"
	case "acpRegistry":
		return "ACP Registry"
	case "opencode":
		return "OpenCode"
	}
	name := instance
	if strings.HasSuffix(strings.ToLower(name), "agent") {
		name = name[:len(name)-len("agent")]
	}
	runes := []rune(strings.TrimSpace(name))
	if len(runes) == 0 {
		return instance
	}
	runes[0] = unicode.ToUpper(runes[0])
	return string(runes)
}

// A completed provider turn owns the thread until its scheduled checkpoint capture finishes.
func holdRunAwaitingCapture(tx *sql.Tx, runs []object) error {
	for _, r := range slices.Backward(runs) {
		if r["status"] == "queued" {
			continue
		}
		if r["status"] != "completed" || r["checkpointId"] != nil {
			return nil
		}
		var waiting bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM orchestration_v2_effect_outbox WHERE effect_id=? AND status IN ('pending','running'))", "effect:checkpoint.capture:"+rawString(r, "id")).Scan(&waiting); err != nil {
			return err
		}
		if waiting {
			r["status"], r["completedAt"] = "waiting", nil
		}
		break
	}
	return nil
}

// Commit the owning command's projection and its notification together.
func (s *Server) recordServerNotice(tx *sql.Tx, c sidebarCommand, input object, ts string, seq int64) (*turn, int64, error) {
	q := queuedSubmission{sidebarCommand: c, input: input, serverNotice: true}
	active, err := q.load(tx)
	if err != nil {
		return nil, 0, err
	}
	if !active {
		return s.recordTurn(tx, input, nil)
	}
	changes, err := q.plan(s, tx, ts)
	if err != nil {
		return nil, 0, err
	}
	if err = c.checkPlannedModes(tx, s.policy, changes); err != nil {
		return nil, 0, err
	}
	seq, err = c.applyChangeBatch(tx, changes, ts, seq)
	return nil, seq, err
}

func (s *Server) commitServerNotice(tx *sql.Tx, command sidebarCommand, ts string, seq int64, messageID, message string, notice object) error {
	var start *turn
	if notice != nil {
		input := object{"type": "message.dispatch", "commandId": command.id, "threadId": command.thread, "messageId": messageID, "text": message, "notification": notice, "attachments": []any{}, "createdBy": "agent", "creationSource": "server", "dispatchMode": object{"type": "queue_after_active"}}
		var err error
		start, seq, err = s.recordServerNotice(tx, command, input, ts, seq)
		if err != nil {
			return err
		}
	}
	if _, err := command.receipt(tx, ts, seq, nil); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.signalStream("shell", false)
	s.signalStream("thread/"+command.thread, false)
	if start != nil {
		s.startTurn(start, message, nil)
	}
	return nil
}
