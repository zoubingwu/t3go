package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"t3go/internal/codex"
)

type turn struct {
	id                                string
	cancel                            context.CancelFunc
	stopRequested                     chan struct{}
	interrupt                         func() error
	session                           *liveCodexControl
	s                                 *Server
	thread, run, selection            object
	cwd                               string
	messageID, itemID, answer, native string

	created                        string
	startEffect, providerSessionID string
	fileChangeStarts               map[string]string
	providerTurn                   object
	prepared                       *preparedRun
	attachments                    []any
	messageContext, messageOrigin  object
}

func event(tx *sql.Tx, thread, command, kind string, payload object, instance any) (int64, error) {
	ts := now()
	key := "event:thread:" + launchIDPart(thread)
	if command != "" {
		key += ":command:" + launchIDPart(command)
	}
	meta := object{"providerInstanceId": instance}
	run, node := payload["runId"], payload["nodeId"]
	switch kind {
	case "provider-thread.updated":
		meta["driver"] = payload["driver"]
	case "run.created", "run.updated":
		run, node = payload["id"], payload["rootNodeId"]
	case "run-attempt.created", "run-attempt.updated":
		node = payload["rootNodeId"]
	case "node.updated":
		node = payload["id"]
	}
	if run != nil {
		meta["runId"] = run
	}
	if node != nil {
		meta["nodeId"] = node
	}
	return appendThreadEvent(tx, key+":"+uuid.NewString(), thread, command, kind, ts, payload, meta)
}

func appendThreadEvent(tx *sql.Tx, key, thread, command, kind, ts string, payload, metadata object) (int64, error) {
	seq, e := threadEventRow(tx, key, thread, command, kind, ts, payload, metadata)
	if e != nil {
		return 0, e
	}
	return seq, advanceThreadProjection(tx, seq, now())
}

func advanceThreadProjection(tx *sql.Tx, seq int64, ts string) error {
	_, err := tx.Exec(`INSERT INTO orchestration_v2_projection_metadata(projection_name,schema_version,last_sequence,updated_at) VALUES('thread-projections',2,?,?) ON CONFLICT(projection_name) DO UPDATE SET schema_version=excluded.schema_version,last_sequence=excluded.last_sequence,updated_at=excluded.updated_at`, seq, ts)
	return err
}
func (t *turn) setRun(tx *sql.Tx, state, cmd string) (int64, error) {
	r := t.run
	r["status"] = state
	ts := now()
	switch state {
	case "running":
		r["startedAt"] = ts
	case "failed", "completed", "interrupted":
		r["completedAt"] = ts
	}
	e := storeRun(tx, r)
	if e != nil {
		return 0, e
	}
	kind := "run.updated"
	if state == "preparing" || state == "starting" && (t.prepared == nil || t.prepared.item == nil) {
		kind = "run.created"
	}
	return event(tx, str(t.thread, "id"), cmd, kind, r, r["providerInstanceId"])
}
func (t *turn) message(tx *sql.Tx, who, text, id, itemID, created, cmd string, streaming bool) (int64, error) {
	tid, rid := str(t.thread, "id"), str(t.run, "id")
	actor, source, kind := "user", "web", "user_message"
	if who == "assistant" {
		actor, source, kind = "agent", "provider", "assistant_message"
	}
	ts := now()
	if who == "user" {
		ts = created
	}
	if who == "assistant" && created == "" {
		t.created = ts
		created = ts
	}
	m := object{"createdBy": actor, "creationSource": source, "id": id, "threadId": tid, "runId": rid, "nodeId": t.run["rootNodeId"], "role": who, "text": text, "attachments": []any{}, "streaming": streaming, "createdAt": created, "updatedAt": ts}
	if who == "user" {
		maps.Copy(m, t.messageOrigin)
		if t.attachments != nil {
			m["attachments"] = t.attachments
		}
		if t.messageContext != nil {
			m["context"] = t.messageContext
		}
	}
	e := storeMessage(tx, m)
	if e != nil {
		return 0, &projectionWriteError{event: "message.updated", err: e}
	}
	if _, e = event(tx, tid, cmd, "message.updated", m, t.run["providerInstanceId"]); e != nil {
		return 0, e
	}
	item := object{"id": itemID, "threadId": tid, "runId": rid, "nodeId": t.run["rootNodeId"], "providerThreadId": t.run["providerThreadId"], "providerTurnId": nil, "nativeItemRef": nil, "parentItemId": nil, "status": "completed", "title": nil, "startedAt": created, "completedAt": ts, "updatedAt": ts, "type": kind, "messageId": id, "text": text}
	if who == "user" {
		item["createdBy"] = actor
		item["creationSource"] = source
		maps.Copy(item, t.messageOrigin)
		delete(item, "delegatedCompletion")
		item["attachments"] = m["attachments"]
		item["inputIntent"] = "turn_start"
		if t.run["freshContext"] == true {
			item["freshContext"] = true
		}
		if t.messageContext != nil {
			item["context"] = t.messageContext
		}
	} else {
		item["streaming"] = streaming
		if streaming {
			item["status"] = "running"
			item["completedAt"] = nil
		}
	}
	if who == "user" {
		applyNotificationItem(item, asObject(m["notification"]))
	}
	return putTurnItem(tx, cmd, item, t.run["providerInstanceId"])
}
func (s *Server) beginTurn(cmd object) (object, error) {
	return s.beginTurnAs(cmd, nil)
}

func (s *Server) beginTurnAs(cmd object, limits *queueCaller) (object, error) {
	if cmd["guestMessageId"] != nil {
		id := rawString(cmd, "threadId")
		if _, err := s.boundedSnapshot(id, snapshotOptions{rowLimit: 1}); err != nil {
			cause := threadSnapshotCause(id, err)
			inner := cause
			for asObject(inner["cause"]) != nil {
				inner = asObject(inner["cause"])
			}
			return nil, dispatchMessageFailure(cmd, rawString(inner, "message"), namedCause("AttachmentClaimError", "Failed to read the guest message.", cause))
		}
		cmd["attachments"] = []any{}
	}
	files, err := s.claimAttachments(cmd, arrayField(cmd, "attachments"), false)
	if err != nil {
		return nil, err
	}
	return s.beginClaimedTurn(cmd, limits, files)
}

func (s *Server) beginClaimedTurn(cmd object, limits *queueCaller, files *attachmentClaim) (result object, err error) {
	defer func() {
		var failure *rpcFailure
		if errors.As(err, &failure) && asObject(failure.value["cause"])["name"] == "OrchestratorDispatchError" {
			return
		}
		files.release()
	}()
	if ctx := asObject(cmd["context"]); ctx != nil {
		cmd["context"] = remapMessageContext(ctx, arrayField(cmd, "attachments"), files)
	}
	cmd["attachments"] = files.items
	id := rawString(cmd, "threadId")
	lock := s.lockQueue(id)
	defer lock.Unlock()
	mode := asObject(cmd["dispatchMode"])["type"]
	if cmd["restartContinuationOfRunId"] == nil && cmd["steerFollowUpOfRunId"] == nil && (mode == "start_immediately" || mode == "queue_after_active" || mode == "defer_start") {
		var known bool
		err = s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM orchestration_command_receipts WHERE command_id=?)", cmd["commandId"]).Scan(&known)
		if err != nil {
			return nil, err
		}
		if !known {
			if err = s.advanceAfterRun(id, queueStart{latestEnded: true}); err != nil {
				return nil, err
			}
		}
	}
	return s.beginWorkspaceTurn(cmd, nil, nil, files, limits)
}

// A launch carrying its first message commits the claim, run and user input together.
func (s *Server) beginWorkspaceTurn(cmd object, prep *launchWorkspace, claim object, files *attachmentClaim, limits *queueCaller) (object, error) {
	id, command := str(cmd, "threadId"), str(cmd, "commandId")
	tx, e := s.db.Begin()
	if e != nil {
		return nil, e
	}
	defer tx.Rollback()
	receiptType := "message.dispatch"
	if claim != nil {
		receiptType = "thread.create"
	}
	if limits != nil {
		if err := limits.checkWrite(tx, cmd); err != nil {
			return nil, err
		}
	}
	if claim == nil && prep == nil {
		dispatch := sidebarCommand{id: command, thread: id, op: receiptType}
		if replay, err := dispatch.replay(tx); err != nil || replay != nil {
			return replay, err
		}
		var nativeChild bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_threads WHERE thread_id=?
 AND json_extract(payload_json,'$.creationSource')='provider' AND json_extract(payload_json,'$.lineage.relationshipToParent')='subagent')`, id).Scan(&nativeChild); err != nil {
			return nil, err
		}
		if nativeChild {
			const detail = "This subagent is run by its provider and cannot take messages. Message the parent thread instead."
			seq, err := threadSequence(tx, id)
			if err != nil {
				return nil, err
			}
			return dispatch.reject(tx, now(), seq, namedCause("OrchestratorSubagentThreadReadOnlyError", detail, nil), detail)
		}
	} else {
		var oldType, owner string
		var seq int64
		e = tx.QueryRow("SELECT aggregate_id,command_type,result_sequence FROM orchestration_command_receipts WHERE command_id=?", command).Scan(&owner, &oldType, &seq)
		if e == nil {
			if owner != id || oldType != receiptType {
				return nil, errors.New("command id already used")
			}
			return object{"sequence": seq}, nil
		}
		if !errors.Is(e, sql.ErrNoRows) {
			return nil, e
		}
	}
	if claim != nil {
		if _, e = s.dispatchThreadTx(tx, claim); e != nil {
			return nil, e
		}
	}
	if claim == nil && prep == nil {
		if cmd["delegatedCompletion"] != nil {
			detail, err := prepareTaskMessage(tx, cmd)
			if err != nil {
				return nil, err
			}
			if detail != "" {
				c := sidebarCommand{id: command, thread: id, op: receiptType}
				seq, err := threadSequence(tx, id)
				if err != nil {
					return nil, err
				}
				return c.reject(tx, now(), seq, c.dispatchCause(detail), detail)
			}
		}
		result, handled, err := s.enqueueMessage(tx, cmd, limits)
		if handled || err != nil {
			if err == nil {
				if files != nil {
					files.committed = true
				}
				if source := rawString(asObject(cmd["sourcePlanRef"]), "threadId"); source != "" && source != id {
					s.signalStream("thread/"+source, false)
				}
				s.signalStream("thread/"+id, false)
				s.signalStream("shell", false)
			}
			return result, err
		}
	}
	t, seq, e := s.recordTurn(tx, cmd, prep)
	if e != nil {
		var failed *projectionWriteError
		if errors.As(e, &failed) {
			// The remaining planned records are the message, its display item and
			// (for a deferred workspace launch) the preparation item.
			var emitted int
			if err := tx.QueryRow("SELECT count(*) FROM orchestration_events WHERE command_id=? AND stream_id=? AND application_event_version=2", command, id).Scan(&emitted); err != nil {
				return nil, err
			}
			count := emitted + 2
			if prep != nil {
				count++
			}
			cause := namedCause("ProjectionStoreApplyEventError", "Failed to apply orchestration projection event "+failed.event+".", sqliteFailure(failed.err))
			cause = namedCause("EventSinkWriteError", fmt.Sprintf("Failed to write %d orchestration V2 event(s).", count), cause)
			cause = namedCause("OrchestratorDispatchError", fmt.Sprintf("Failed to dispatch orchestration command %s (%s).", receiptType, command), cause)
			if prep == nil {
				return nil, dispatchMessageFailure(cmd, databaseErrorDetail(failed.err), cause)
			}
			return nil, &launchDispatchError{cause: cause}
		}
		return nil, e
	}
	var parent string
	if claim == nil && prep == nil {
		parent = followupParent(t.thread, cmd)
	}
	if parent != "" {
		ts := rawString(t.run, "requestedAt")
		changes, err := followupChanges(tx, parent, t.thread, cmd, t.run, ts)
		if err != nil {
			return nil, err
		}
		c := sidebarCommand{id: command, thread: id, op: receiptType}
		seq, err = c.applyChangeBatch(tx, changes, ts, seq)
		if err != nil {
			return nil, err
		}
		for _, change := range changes {
			if change.kind == "run.updated" && change.payload["id"] == t.run["id"] {
				t.run["delegatedTaskId"] = change.payload["delegatedTaskId"]
			}
		}
		if len(changes) == 0 {
			parent = ""
		}
	}
	if claim != nil {
		_, e = tx.Exec("UPDATE orchestration_command_receipts SET result_sequence=? WHERE command_id=?", seq, command)
	} else {
		_, e = tx.Exec("INSERT INTO orchestration_command_receipts(command_id,aggregate_kind,aggregate_id,accepted_at,result_sequence,status,command_type) VALUES(?,'thread',?,?,?,'accepted','message.dispatch')", command, id, now(), seq)
	}
	if e != nil {
		return nil, e
	}
	if e = tx.Commit(); e != nil {
		return nil, e
	}
	if files != nil {
		files.committed = true
	}
	if parent != "" {
		s.signalStream("thread/"+parent, false)
	}
	s.startTurn(t, rawString(cmd, "text"), prep)
	return object{"sequence": seq}, nil
}

func (s *Server) recordTurn(tx *sql.Tx, cmd object, prep *launchWorkspace) (*turn, int64, error) {
	id, command, mid := str(cmd, "threadId"), str(cmd, "commandId"), str(cmd, "messageId")
	thread, e := threadRow(tx, id)
	if e != nil {
		if prep == nil && errors.Is(e, sql.ErrNoRows) {
			detail := "No orchestration projection exists for thread " + id + "."
			cause := namedCause("OrchestratorProjectionError", "Failed to load orchestration projection for thread "+id+".", namedCause("ProjectionStoreThreadNotFoundError", detail, nil))
			return nil, 0, dispatchMessageFailure(cmd, detail, cause)
		}
		return nil, 0, e
	}
	ts := now()
	guest, detail := planGuestSend(thread, cmd, ts)
	if detail != "" {
		c := sidebarCommand{id: command, thread: id, op: "message.dispatch"}
		seq, err := threadSequence(tx, id)
		if err != nil {
			return nil, 0, err
		}
		_, err = c.reject(tx, ts, seq, c.dispatchCause(detail), detail)
		return nil, 0, err
	}
	input := rawString(cmd, "text")
	if id == "" || command == "" || mid == "" || strings.TrimSpace(input) == "" && len(arrayField(cmd, "attachments")) == 0 {
		return nil, 0, errors.New("text, threadId, messageId and commandId are required")
	}

	if thread["archivedAt"] != nil || thread["deletedAt"] != nil {
		return nil, 0, errors.New("thread is not active")
	}
	if cmd["createdBy"] == "user" && (cmd["notification"] != nil || cmd["delegatedCompletion"] != nil) {
		detail := "Notifications must be server- or provider-created queued messages."
		if cmd["notification"] == nil {
			detail = "Delegated completion delivery must be a server-created queued message."
		}
		seq, err := threadSequence(tx, id)
		if err != nil {
			return nil, 0, err
		}
		c := sidebarCommand{id: command, op: "message.dispatch", thread: id}
		_, err = c.reject(tx, now(), seq, c.dispatchCause(detail), detail)
		return nil, 0, err
	}
	if detail := outputPromptProblem(asObject(cmd["outputSchema"]), strings.Trim(input, jsWhitespace), len(arrayField(cmd, "attachments"))); detail != "" {
		c := sidebarCommand{id: command, thread: id, op: "message.dispatch"}
		seq, err := threadSequence(tx, id)
		if err != nil {
			return nil, 0, err
		}
		_, err = c.reject(tx, now(), seq, c.dispatchCause(detail), detail)
		return nil, 0, err
	}
	if err := (sidebarCommand{id: command, op: "message.dispatch", thread: id}).checkMode(s.policy, rawString(thread, "runtimeMode"), true); err != nil {
		return nil, 0, err
	}
	model, _ := thread["modelSelection"].(map[string]any)
	if choice, ok := cmd["modelSelection"].(map[string]any); ok {
		model = choice
	}
	instance := rawString(model, "instanceId")
	if instance == "" || str(model, "model") == "" {
		return nil, 0, errors.New("unsupported provider instance")
	}
	raw, e := s.runtimeSettings()
	if e != nil {
		return nil, 0, e
	}
	if !projectProviderEnabled(raw, rawString(thread, "projectId"), instance) || configuredProvider(raw, instance).driver != "codex" {
		return nil, 0, errors.New("unsupported provider instance")
	}
	var active, ordinal int
	var cwd string
	if e = tx.QueryRow("SELECT count(*) FILTER(WHERE status IN ('running','starting','waiting','preparing')),coalesce(max(ordinal),0)+1 FROM orchestration_v2_projection_runs WHERE thread_id=?", id).Scan(&active, &ordinal); e != nil {
		return nil, 0, e
	}
	if active != 0 {
		return nil, 0, errors.New("thread already has an active run")
	}
	if cwd, e = turnWorkspace(tx, thread); e != nil {
		return nil, 0, e
	}
	rid := uuid.NewString()
	r := object{"id": rid, "threadId": id, "ordinal": ordinal, "providerInstanceId": instance, "modelSelection": model, "providerThreadId": thread["activeProviderThreadId"], "userMessageId": mid, "rootNodeId": nil, "activeAttemptId": nil, "status": "starting", "requestedAt": ts, "startedAt": nil, "completedAt": nil, "checkpointId": nil, "contextHandoffId": nil}
	if cmd["freshContext"] == true {
		r["freshContext"] = true
		thread["activeProviderThreadId"] = nil
	}
	if schema := cmd["outputSchema"]; schema != nil {
		r["outputSchema"] = schema
	}
	t := &turn{messageOrigin: messageOrigin(cmd), messageContext: asObject(cmd["context"]), attachments: arrayField(cmd, "attachments"), s: s, thread: thread, selection: model, run: r, cwd: cwd, messageID: uuid.NewString(), itemID: uuid.NewString()}
	if native := str(thread, "activeProviderThreadId"); native != "" {
		var nativeRef sql.NullString
		if e = tx.QueryRow("SELECT json_extract(payload_json,'$.nativeThreadRef.nativeId') FROM orchestration_v2_projection_provider_threads WHERE thread_id=? AND provider_thread_id=? AND driver='codex' AND provider_instance_id=?", id, native, instance).Scan(&nativeRef); e != nil {
			return nil, 0, errors.New("provider thread cannot be resumed")
		}
		t.native = nativeRef.String
	}
	itemID := "turn-item:message:" + launchIDPart(mid)
	if prep != nil {
		r["workspacePreparation"] = prep.strategy
	}
	if guest != nil {
		c := sidebarCommand{id: command, thread: id, op: "message.dispatch"}
		if _, e = c.applyChangeBatch(tx, []threadChange{*guest}, ts, 0); e != nil {
			return nil, 0, e
		}
	}
	if e = t.prepareMessageThread(tx, cmd, ts); e != nil {
		return nil, 0, e
	}
	if prep == nil && isQueueReleaseInput(cmd) {
		held, err := storedObjects(tx, "OrchestrationV2RunJson", `SELECT payload_json FROM orchestration_v2_projection_runs WHERE thread_id=? AND status='queued' AND json_extract(payload_json,'$.queueHeld') IS 1 ORDER BY ordinal`, id)
		if err != nil {
			return nil, 0, err
		}
		c := sidebarCommand{id: command, thread: id, op: "message.dispatch"}
		for _, r := range held {
			change := releaseQueuedRun(r, ts)
			if _, err = change.append(tx, c, c.id); err != nil {
				return nil, 0, err
			}
			if err = change.project(tx, c); err != nil {
				return nil, 0, err
			}
		}
	}
	if cmd["delegatedCompletion"] != nil {
		if err := stampTaskWork(tx, id, r); err != nil {
			return nil, 0, err
		}
	}
	if e = t.startExecution(tx, command, prep != nil); e != nil {
		return nil, 0, e
	}
	seq, e := t.message(tx, "user", input, mid, itemID, ts, command, false)
	if e == nil && prep != nil {
		seq, e = putTurnItem(tx, command, t.prepared.item, t.run["providerInstanceId"])

	}
	if e != nil {
		return nil, 0, e
	}
	return t, seq, nil
}
func (s *Server) startTurn(t *turn, input string, prep *launchWorkspace) {
	id := str(t.thread, "id")
	ctx, cancel := context.WithCancel(s.ctx)
	s.mu.Lock()
	t.id = rawString(t.run, "id")
	t.cancel = cancel
	t.stopRequested = make(chan struct{})
	s.runs[id] = t
	s.mu.Unlock()
	s.jobs.Add(1)
	go func() {
		defer s.jobs.Done()
		defer cancel()
		defer func() {
			s.mu.Lock()
			if s.runs[id] == t {
				delete(s.runs, id)
			}
			s.mu.Unlock()
		}()
		var err error
		if msg := s.policy.modeRefusal(rawString(t.thread, "runtimeMode"), true); msg != "" {
			err = errors.New(msg)
		}
		if prep != nil && err == nil {
			t.cwd, err = prep.prepare(ctx, t)
			if err != nil && ctx.Err() == nil {
				if e := t.recordPreparation(prep.command, "failed", err); e == nil {
					return
				} else {
					fmt.Fprintln(os.Stderr, "persist preparation failure:", e)
				}
			}
		}
		if err == nil {
			err = t.startInWorkspace(ctx, input)
		}
		if s.ctx.Err() != nil {
			return
		}
		state := "completed"
		if err != nil {
			state = "failed"
			if ctx.Err() != nil || errors.Is(err, errTurnInterrupted) || isInterruptFailure(err) {
				state = "interrupted"
			}
		}
		if finishErr := t.finish(state, err); finishErr != nil {
			fmt.Fprintln(os.Stderr, "persist Codex turn:", finishErr)
		} else if s.ctx.Err() == nil {
			lock := s.lockQueue(id)
			defer lock.Unlock()
			if nextErr := s.advanceAfterRun(id, queueStart{ended: rawString(t.run, "id")}); nextErr != nil {
				fmt.Fprintln(os.Stderr, "start queued turn:", nextErr)
			}
		}
	}()
	s.notify("thread/" + id)
	s.notify("shell")
}
func (t *turn) finish(state string, problem error) error {
	tx, e := t.s.db.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	if err := t.checkStart(tx); errors.Is(err, errDeletedTurn) {
		// Native completion can arrive after the run was cancelled or its content was purged.
		// Only the provider acknowledgement still belongs to this callback.
		if t.providerTurn == nil {
			return nil
		}
		if e = t.finishProviderTurn(tx, state, now()); e != nil {
			return e
		}
		if e = tx.Commit(); e != nil {
			return e
		}
		t.changed()
		return nil
	} else if errors.Is(err, errTurnInterrupted) {
		return nil
	} else if err != nil {
		return err
	}
	var handoffErr *handoffStartError
	if state == "failed" {
		errors.As(problem, &handoffErr)
	}
	var startFailure *turnStartFailure
	if state == "failed" && errors.As(problem, &startFailure) && t.prepared != nil {
		if e = t.recordStartFailure(tx, startFailure); e != nil {
			return e
		}
	} else if e = t.finishExecution(tx, state, handoffErr); e != nil {
		return e
	}
	var control runControl
	if t.providerTurn != nil {
		if settledCapture(t.run) && t.prepared != nil && t.prepared.node["checkpointScopeId"] != nil {
			if e = enqueueCheckpoint(tx, rawString(t.thread, "id"), t.run["id"], t.prepared.node["checkpointScopeId"], now()); e != nil {
				return e
			}
		}
	}
	if t.providerTurn != nil || handoffErr != nil {
		if e = t.idleProviderThread(tx); e != nil {
			return e
		}
	}
	if t.providerTurn != nil {
		if err := t.s.finishProviderControl(tx, rawString(t.thread, "id"), rawString(t.providerTurn, "id"), problem, &control); err != nil {
			return err
		}
	}
	if problem != nil && state == "failed" {
		fmt.Fprintln(os.Stderr, "Codex turn:", problem)
	}
	if handoffErr != nil {
		if e = t.completeStartEffect(tx, now()); e != nil {
			return e
		}
	} else if t.startEffect != "" && problem != nil && startFailure == nil {
		if _, e = tx.Exec("UPDATE orchestration_v2_effect_outbox SET status='failed',lease_owner=NULL,last_error=?,updated_at=?,completed_at=? WHERE effect_id=? AND status='running'", problem.Error(), now(), now(), t.startEffect); e != nil {
			return e
		}
	}
	delivery := t.messageOrigin["delegatedCompletion"] != nil
	if delivery {
		d := threadSettlement{tx: tx, thread: t.thread}
		if err := d.settleTaskDelivery(t.run["userMessageId"], now(), true); err != nil {
			return err
		}
		for _, change := range d.changes {
			if err := storeSystemThreadChange(tx, rawString(t.thread, "id"), change); err != nil {
				return err
			}
		}
	}
	if e = tx.Commit(); e != nil {
		return e
	}
	if delivery || asObject(t.thread["lineage"])["relationshipToParent"] == "subagent" {
		t.s.requestTaskWakes()
	}
	t.s.refreshPullProject(rawString(t.thread, "projectId"))
	t.s.wakeEffects()
	t.changed()
	control.notifyChildren(t.s)
	t.s.settlement.wakeThread(rawString(t.thread, "id"))
	return nil
}
func (t *turn) finishExecution(tx *sql.Tx, state string, handoffErr *handoffStartError) error {
	var e error
	if e = t.finishProviderTurn(tx, state, now()); e != nil {
		return e
	}
	if t.prepared != nil {
		if e = t.prepared.writeAttempt(tx, "", state); e != nil {
			return e
		}
	}
	if handoffErr != nil {
		if e = t.recordHandoffFailure(tx, handoffErr); e != nil {
			return e
		}
	}
	if state == "interrupted" {
		if e = t.saveInterruptResult(tx); e != nil {
			return e
		}
	}
	if _, e = t.setRun(tx, state, ""); e != nil {
		return e
	}
	if t.prepared != nil {
		if e = t.prepared.writeNode(tx, ""); e != nil {
			return e
		}
	}
	return nil
}

func (t *turn) changed() { t.s.notify("thread/" + str(t.thread, "id")); t.s.notify("shell") }
func (t *turn) bindNative(native string, recoverHistory bool) error {
	if recoverHistory {
		t.s.codexSession.mu.Lock()
		defer t.s.codexSession.mu.Unlock()
	}
	tx, e := t.s.db.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	if err := t.checkStart(tx); err != nil {
		return err
	}
	id := str(t.thread, "id")
	pt := rawString(t.run, "providerThreadId")
	ts := now()
	var payload []byte
	if e = tx.QueryRow("SELECT payload_json FROM orchestration_v2_projection_provider_threads WHERE thread_id=? AND provider_thread_id=?", id, pt).Scan(&payload); e != nil {
		return e
	}
	var p object
	if e = json.Unmarshal(payload, &p); e != nil {
		return e
	}
	var recoveryItem object
	if recoverHistory {
		recoveryItem, e = t.prepareResumeRecovery(tx, ts)
		if e != nil {
			return e
		}
		p["contextUsage"], p["nativeConversationHeadRef"] = nil, nil
	}
	codexThreadEventFields(p)
	p["nativeThreadRef"] = object{"driver": "codex", "nativeId": native, "strength": "strong"}
	p["status"], p["updatedAt"], p["lastRunOrdinal"] = "active", ts, t.run["ordinal"]
	if _, ok := p["contextUsage"]; !ok {
		p["contextUsage"] = nil
	}
	if p["firstRunOrdinal"] == nil {
		p["firstRunOrdinal"] = t.run["ordinal"]
	}
	if e = storeProviderThread(tx, p); e != nil {
		return e
	}
	if _, e = event(tx, id, "", "provider-thread.updated", p, p["providerInstanceId"]); e != nil {
		return e
	}
	cur, e := threadRow(tx, id)
	if e != nil {
		return e
	}
	cur["activeProviderThreadId"] = pt
	cur["updatedAt"] = ts
	_, e = tx.Exec("UPDATE orchestration_v2_projection_threads SET active_provider_thread_id=?,payload_json=?,updated_at=? WHERE thread_id=?", pt, jsonValue(cur), ts, id)
	if e != nil {
		return e
	}
	if recoveryItem != nil {
		base := int64(queueNumber(t.run, "ordinal")) * 1_000_000
		_, e = tx.Exec(`INSERT INTO orchestration_v2_turn_item_positions(thread_id,turn_item_id,ordinal)
 SELECT ?1,?2,CASE WHEN coalesce(min(ordinal),?4)>?3 THEN ?3 ELSE max(ordinal)+1 END FROM orchestration_v2_turn_item_positions WHERE thread_id=?1 AND ordinal BETWEEN ?3 AND ?4
 ON CONFLICT(thread_id,turn_item_id) DO NOTHING`, id, recoveryItem["id"], base, base+999999)
		if e != nil {
			return e
		}
		if e = storeSystemThreadChange(tx, id, threadChange{"turn-item.updated", ts, recoveryItem, changeMeta(t.run["id"], nil, t.run["providerInstanceId"], nil), nil}); e != nil {
			return e
		}
	}
	t.run["providerThreadId"] = pt
	if _, e = t.setRun(tx, "running", ""); e != nil {
		return e
	}
	if t.prepared != nil {
		t.prepared.attempt["startedModes"] = object{"runtimeMode": t.thread["runtimeMode"], "interactionMode": t.thread["interactionMode"]}
		t.prepared.attempt["nativeThreadId"] = native
		if e = t.prepared.setExecution(tx, "", "running"); e != nil {
			return e
		}
	}
	return tx.Commit()
}
func (t *turn) startInWorkspace(ctx context.Context, input string) error {
	release, err := t.s.reservations.acquire(ctx, t.cwd, false)
	if err != nil {
		return err
	}
	defer release()
	started := release
	if rawString(t.thread, "worktreePath") != "" {
		done, err := t.acquireRestoredWorkspace(ctx)
		if err != nil {
			return err
		}
		defer done()
		started = func() { done(); release() }
	}
	t.s.prepareCheckpoint(ctx, t)
	return t.execute(ctx, input, started)
}

func (t *turn) execute(ctx context.Context, input string, started func()) error {
	for {
		next, reopen, err := t.executeSession(ctx, input, started)
		if !reopen {
			return err
		}
		input = next
	}
}

func (t *turn) executeSession(ctx context.Context, input string, started func()) (string, bool, error) {
	instance := rawString(t.selection, "instanceId")
	err := t.s.exportReaders.QueryRowContext(ctx, "SELECT coalesce(provider_session_id,?) FROM orchestration_v2_projection_provider_threads WHERE provider_thread_id=? AND provider_instance_id=?", codexSessionID(instance), t.run["providerThreadId"], instance).Scan(&t.providerSessionID)
	if err != nil {
		return "", false, err
	}
	client, e := t.s.openCodex(ctx, instance)
	if e != nil {
		return "", false, &turnStartFailure{e, "provider-session-open-failure", "Provider session failed to open"}
	}
	defer client.Close()
	params, e := codex.Mode(str(t.thread, "runtimeMode"))
	if e != nil {
		return "", false, e
	}
	oldNative := t.native
	var uncertain bool
	if t.native != "" {
		err := t.s.exportReaders.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_context_handoffs WHERE thread_id=? AND to_provider_thread_id=? AND json_extract(payload_json,'$.delivery.status')='pending' AND json_extract(payload_json,'$.delivery.nativeThreadId')=?)`, t.thread["id"], t.run["providerThreadId"], t.native).Scan(&uncertain)
		if err != nil {
			return "", false, err
		}
		if uncertain {
			t.native = ""
		}
	}
	method := "thread/start"
	p := object{"cwd": t.cwd, "model": t.selection["model"]}
	if t.native != "" {
		method = "thread/resume"
		p["threadId"] = t.native
	}
	opening, opened := sessionAttach, sessionTurnReady
	if t.native != "" {
		opening, opened = sessionResume, sessionResumed
	}
	if e = t.publishCodexSession(opening); e != nil {
		return "", false, e
	}
	config, _ := client.Call("config/read", object{"cwd": t.cwd, "includeLayers": false})
	mcp, releaseMcp := t.s.codexMcpConfig(t.thread, rawString(t.selection, "instanceId"), asObject(asObject(config["config"])["mcp_servers"]))
	p["config"] = mcp
	defer releaseMcp()
	result, e := client.Call(method, p)
	if !uncertain && (e == nil || opened == sessionResumed) {
		if sessionErr := t.publishCodexSession(opened); sessionErr != nil && e == nil {
			return "", false, sessionErr
		}
	}
	if e != nil {
		return "", false, e
	}
	thread, _ := result["thread"].(map[string]any)
	native := str(thread, "id")
	if native == "" {
		return "", false, errors.New("Codex returned an empty thread id")
	}
	if uncertain && oldNative == native {
		return "", false, errors.New("Codex reused the native thread after uncertain history delivery")
	}
	if e = t.bindNative(native, uncertain); e != nil {
		return "", false, e
	}
	t.changed()
	retired := map[string]bool{}
	for {
		problem := t.executeAttempt(ctx, client, native, maps.Clone(params), input, started, retired)
		previous := rawString(asObject(t.providerTurn["nativeTurnRef"]), "nativeId")
		previousThread := t.run["providerThreadId"]
		next, again, err := t.takeRestart(problem)
		if err != nil {
			return "", false, err
		}
		if !again {
			return "", false, problem
		}
		if rawString(t.selection, "instanceId") != instance {
			if previousThread != t.run["providerThreadId"] {
				client.Event = nil
				_, err := client.Call("thread/unsubscribe", object{"threadId": native})
				if err != nil {
					return "", false, err
				}
			}
			return next, true, nil
		}
		retired[previous] = true
		input = next
		if err := t.bindNative(native, false); err != nil {
			return "", false, err
		}
	}
}

func (t *turn) executeAttempt(ctx context.Context, client *codex.Client, native string, params object, input string, started func(), retired map[string]bool) error {
	var e error
	params["threadId"] = native
	params["cwd"] = t.cwd
	params["model"] = t.selection["model"]
	prompt := withMessageSender(t.messageOrigin, projectMessageContext(input, t.messageContext))
	delivery, e := t.deliverHistory(client, native, prompt, handoffSlashCommand(input))
	if e != nil {
		return e
	}
	if delivery != nil {
		prompt = delivery.inline + "\n\nUser message:\n" + prompt
	}
	params["input"], e = t.s.codexInput(outputPrompt(prompt, t.run["outputSchema"]), t.attachments)
	if e != nil {
		return e
	}
	params["summary"] = "auto"
	applyCodexSelection(params, t.selection, rawString(t.thread, "interactionMode"))
	accept := func(turn object) error {
		id := rawString(turn, "id")
		t.s.mu.Lock()
		t.interrupt = func() error { return client.Interrupt(native, id) }
		if t.session == nil {
			t.session = &liveCodexControl{client: client, native: native, turn: id, provider: rawString(t.run, "providerThreadId"), sessionID: t.providerSessionID, ended: make(chan struct{}), work: make(map[string]bool)}
		}
		t.s.mu.Unlock()
		if t.native != "" && t.providerTurn == nil {
			if err := t.publishCodexSession(sessionTurnReady); err != nil {
				return err
			}
		}
		err := t.acceptProviderTurn(turn)
		if err == nil {
			started()
		}
		return err
	}
	defer func() {
		t.s.mu.Lock()
		t.interrupt = nil
		if t.session != nil {
			close(t.session.ended)
		}
		t.session = nil
		t.s.mu.Unlock()
	}()
	client.InterruptAck = func() {
		if t.providerTurn != nil {
			t.s.watchInterrupt(ctx, rawString(t.thread, "id"), rawString(t.providerTurn, "id"))
		}
	}
	done := false
	var pending error
	client.RestartRejected = func(id, message string) {
		if asObject(t.providerTurn["nativeTurnRef"])["nativeId"] == id {
			pending = &codex.InterruptError{Message: message}
			done = true
		}
	}
	var lastFlush time.Time
	client.Event = func(f codex.Frame) error {
		if len(retired) != 0 && (retired[rawString(f.Params, "turnId")] || retired[rawString(asObject(f.Params["turn"]), "id")]) && len(f.ID) == 0 {
			return nil
		}
		if len(f.ID) > 0 {
			if f.Method == "mcpServer/elicitation/request" {
				if rawString(f.Params, "threadId") != native || f.Params["turnId"] != nil && f.Params["turnId"] != asObject(t.providerTurn["nativeTurnRef"])["nativeId"] {
					return client.Reply(f, object{"action": "cancel"})
				}
				return t.approval(ctx, client, f)
			}
			if strings.HasSuffix(f.Method, "/requestApproval") {
				return t.approval(ctx, client, f)
			}
			return fmt.Errorf("unsupported Codex request %q", f.Method)
		}
		if owner := str(f.Params, "threadId"); owner != "" && owner != native {
			return nil
		}
		t.trackCodexWork(f)
		if f.Method == "item/commandExecution/outputDelta" || (f.Method == "item/started" || f.Method == "item/completed") && slices.Contains([]string{"commandExecution", "fileChange", "webSearch"}, rawString(asObject(f.Params["item"]), "type")) {
			return t.codexToolNotification(f)
		}
		switch f.Method {
		case "turn/started":
			return accept(asObject(f.Params["turn"]))
		case "item/agentMessage/delta":
			d, _ := f.Params["delta"].(string)
			t.answer += d
			if time.Since(lastFlush) > 200*time.Millisecond {
				tx, e := t.s.db.Begin()
				if e != nil {
					return e
				}
				defer tx.Rollback()
				if _, e = t.message(tx, "assistant", t.answer, t.messageID, t.itemID, t.created, "", true); e != nil {
					return e
				}
				if e = tx.Commit(); e != nil {
					return e
				}
				lastFlush = time.Now()
				t.changed()
			}
		case "item/completed":
			item, _ := f.Params["item"].(map[string]any)
			if str(item, "type") == "agentMessage" {
				if value, ok := item["text"].(string); ok {
					t.answer = value
				}
				tx, e := t.s.db.Begin()
				if e != nil {
					return e
				}
				defer tx.Rollback()
				if _, e = t.message(tx, "assistant", t.answer, t.messageID, t.itemID, t.created, "", false); e != nil {
					return e
				}
				if e = tx.Commit(); e != nil {
					return e
				}
				t.answer = ""
				t.itemID = uuid.NewString()
				t.messageID = uuid.NewString()

				t.created = ""
				lastFlush = time.Time{}
				t.changed()
			}
		case "turn/completed":
			done = true
			turn, _ := f.Params["turn"].(map[string]any)
			status := str(turn, "status")
			if (status == "interrupted" || status == "failed" || status == "completed") && str(turn, "id") == asObject(t.providerTurn["nativeTurnRef"])["nativeId"] {
				if err := t.endOpenCodexTools(status); err != nil {
					return err
				}
			}
			if status == "interrupted" {
				pending = errTurnInterrupted
			} else if !slices.Contains([]string{"completed", ""}, status) {
				pending = fmt.Errorf("Codex turn %s", status)
			}
		}
		return nil
	}
	reply, e := client.Call("turn/start", params)
	if e != nil {
		return e
	}
	if delivery != nil {
		if err := t.saveHandoffDelivery(delivery, native, "inline"); err != nil {
			return err
		}
	}
	if e = accept(asObject(reply["turn"])); e != nil {
		return e
	}
	for !done {
		if e = client.Read(); e != nil {
			return e
		}
	}
	return pending
}

func turnWorkspace(tx *sql.Tx, thread object) (string, error) {
	var cwd string
	err := tx.QueryRow("SELECT workspace_root FROM projection_projects WHERE project_id=? AND deleted_at IS NULL", thread["projectId"]).Scan(&cwd)
	if worktree := rawString(thread, "worktreePath"); worktree != "" {
		cwd = worktree
	}
	return cwd, err
}
