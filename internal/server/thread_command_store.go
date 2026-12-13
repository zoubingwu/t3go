package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

type sidebarCommand struct {
	groupsEnabled  bool
	id, op, thread string
	edit           *queuedEdit
	control        *runControl
	guest          *guestShareChange
	provider       *providerCommand
	rollback       *rollbackCommand
	mcp            *queueCaller
	steer          *queuedSteer
	retry          *preparationRetry
	continuation   *metadataContinuation
}

func (c sidebarCommand) dispatchCause(reason any) object {
	return object{"name": "OrchestratorDispatchError", "message": fmt.Sprintf("Failed to dispatch orchestration command %s (%s).", c.op, c.id), "cause": reason}
}
func (c sidebarCommand) failure(cause object, detail string) error {
	return &rpcFailure{object{"_tag": "OrchestrationV2DispatchCommandError", "commandId": c.id, "commandType": c.op, "message": detail, "detail": detail, "cause": cause}}
}
func (c sidebarCommand) receipt(tx *sql.Tx, ts string, seq int64, reason any) (bool, error) {
	status := "accepted"
	if reason != nil {
		status = "rejected"
	}
	result, err := tx.Exec("INSERT INTO orchestration_command_receipts(command_id,aggregate_kind,aggregate_id,accepted_at,result_sequence,status,error,command_type) VALUES(?,'thread',?,?,?,?,?,?) ON CONFLICT(command_id) DO NOTHING", c.id, c.thread, ts, seq, status, reason, c.op)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n != 0, err
}

type receiptConflictDefect string

func (e receiptConflictDefect) Error() string { return string(e) }
func (e receiptConflictDefect) failure() object {
	return object{"_tag": "Die", "defect": object{"name": "Error", "message": string(e)}}
}

func (c sidebarCommand) writeFailure(stage string, kind string, err error, count int) error {
	var cause object
	switch stage {
	case "event":
		cause = namedCause("EventStoreAppendEventsError", fmt.Sprintf("Failed to append %d agent orchestration event(s).", count), persistenceSQLCause("OrchestrationEventStore.appendAgentEvents:insert", err))
	case "projection":
		cause = sqliteFailure(err)
		if kind == "thread.visit-recorded" {
			cause = namedCause("ProjectionStoreApplyEventError", "Failed to apply orchestration projection event thread.visited.", cause)
		} else if kind == "thread.pull-request-link-updated" {
			cause = namedCause("ProjectionStoreApplyEventError", "Failed to apply orchestration projection event thread.pull-request-synced.", cause)
		}
		cause = namedCause("ProjectionStoreApplyEventError", "Failed to apply orchestration projection event "+kind+".", cause)
	case "outbox":
		cause = namedCause("EffectOutboxError", "Orchestration effect outbox enqueue failed.", sqliteFailure(err))
	case "cancel-unsettled":
		cause = namedCause("EffectOutboxError", "Orchestration effect outbox cancel-unsettled failed.", sqliteFailure(err))
	case "receipt":
		cause = namedCause("CommandReceiptStoreWriteError", "Failed to write orchestration V2 command receipt "+c.id+".", persistenceSQLCause("OrchestrationCommandReceiptRepository.insertIfAbsent:query", err))
	}
	if kind != "" {
		cause = namedCause("EventSinkWriteError", fmt.Sprintf("Failed to write %d orchestration V2 event(s).", count), cause)
	}
	return c.failure(c.dispatchCause(cause), databaseErrorDetail(err))
}

func (c sidebarCommand) reject(tx *sql.Tx, ts string, seq int64, cause object, detail string) (object, error) {
	if _, err := c.receipt(tx, ts, seq, detail); err != nil {
		return nil, c.writeFailure("receipt", "", err, 0)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if c.edit != nil && cause["name"] == "OrchestratorDispatchError" {
		cause = object{"name": "OrchestratorCommandRejectedError", "message": "Orchestration command " + c.op + " (" + c.id + ") was rejected before commit.", "cause": cause["cause"]}
	}
	return nil, c.failure(cause, detail)
}

func (c sidebarCommand) replay(tx *sql.Tx) (object, error) {
	var owner, status string
	var reason sql.NullString
	var seq int64
	err := tx.QueryRow("SELECT aggregate_id,status,error,result_sequence FROM orchestration_command_receipts WHERE command_id=? AND aggregate_kind='thread'", c.id).Scan(&owner, &status, &reason, &seq)
	if err == nil {
		if status == "rejected" {
			if !reason.Valid {
				reason.String = "Previously rejected."
			}
			detail := "Command " + c.id + " was previously rejected: " + reason.String
			return nil, c.failure(namedCause("OrchestratorCommandPreviouslyRejectedError", detail, nil), detail)
		}
		if owner != c.thread {
			detail := fmt.Sprintf("Command %s was already handled for thread %s and cannot be replayed for %s.", c.id, owner, c.thread)
			return nil, c.failure(namedCause("OrchestratorCommandIdConflictError", detail, nil), detail)
		}
		return object{"sequence": seq}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return nil, nil
}

func (c sidebarCommand) changes(tx *sql.Tx, input object, ts string) ([]threadChange, error) {
	if c.edit != nil && strings.Trim(rawString(input, "text"), jsWhitespace) == "" {
		detail := "Queued run " + rawString(input, "runId") + " cannot be edited to an empty message."
		return nil, c.failure(c.dispatchCause(detail), detail)
	}
	var raw []byte
	err := tx.QueryRow("SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id=?", c.thread).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		detail := "No orchestration projection exists for thread " + c.thread + "."
		cause := namedCause("OrchestratorProjectionError", "Failed to load orchestration projection for thread "+c.thread+".", namedCause("ProjectionStoreThreadNotFoundError", detail, nil))
		return nil, c.failure(cause, detail)
	}
	if err != nil {
		return nil, err
	}
	t, _ := decodeStoredJSON("OrchestrationV2AppThreadJson", raw).(object)
	if t == nil {
		return nil, c.schemaFailure(&projectionSchemaError{"OrchestrationV2AppThreadJson", raw}, false)
	}
	if c.retry != nil || c.continuation != nil {
		if detail := handoffWriteRefusal(asObject(t["handoff"])); detail != "" {
			return nil, c.failure(namedCause("OrchestratorThreadMovedError", detail, nil), detail)
		}
	}
	mutation := c
	if c.op == "thread.auto-settle" {
		detail, err := c.autoSettleGuard(tx, t, input, ts)
		if err != nil {
			var schema *projectionSchemaError
			if errors.As(err, &schema) {
				return nil, c.schemaFailure(schema, true)
			}
			return nil, err
		}
		if detail != "" {
			return nil, c.failure(c.dispatchCause(detail), detail)
		}
		mutation.op = "thread.settle"
	}
	if t["deletedAt"] != nil && c.op == "checkpoint.rollback.fail" {
		return nil, nil
	}
	if t["deletedAt"] != nil && c.control == nil && c.op != "provider-session.detach" && c.op != "queue.resume" && c.op != retryPreparation && !strings.HasPrefix(c.op, "queued-run.") {
		detail := "Thread " + c.thread + " is deleted."
		return nil, c.failure(mutation.dispatchCause(detail), detail)
	}
	changes, detail, err := mutation.planChanges(tx, t, input, ts)
	if err != nil {
		var schema *projectionSchemaError
		if errors.As(err, &schema) {
			return nil, c.schemaFailure(schema, true)
		}
		return nil, err
	}
	if detail != "" {
		return nil, c.failure(mutation.dispatchCause(detail), detail)
	}
	return changes, nil
}

func (s *Server) changeThreadSidebar(input object) (object, error) {
	return s.changeThreadAs(input, nil)
}

func (s *Server) prepareSidebarCommand(input object, caller *queueCaller) sidebarCommand {
	c := sidebarCommand{id: rawString(input, "commandId"), op: rawString(input, "type"), thread: rawString(input, "threadId"), mcp: caller}
	if c.op == "thread.stop" || c.op == "run.interrupt" || c.op == "subagent.stop" {
		c.control = &runControl{}
	}
	switch c.op {
	case "thread.group.set":
		c.groupsEnabled = s.groupsEnabled()
	case "thread.metadata.update":
		if asObject(input["continuation"]) != nil {
			c.continuation = &metadataContinuation{server: s}
		}
		if _, hasPath := input["worktreePath"]; hasPath || input["title"] != nil {
			c.provider = &providerCommand{server: s}
		}
	case "thread.guest-share.close", "thread.guest-message.dismiss", "thread.guest-share.open", "thread.guest-share.redeem", "thread.guest-message.submit":
		c.guest = &guestShareChange{}
	case retryPreparation:
		c.retry = &preparationRetry{}
	case "thread.tool-overrides.set", moveWorkspaceCommand, "thread.model-selection.set", "thread.runtime-mode.set", "thread.interaction-mode.set", "provider.switch", "provider-session.detach":
		c.provider = &providerCommand{server: s}
	}
	if c.op == queuePromote {
		c.steer = &queuedSteer{server: s}
		c.control = &runControl{}
	}
	if c.op == "checkpoint.rollback" {
		c.rollback = &rollbackCommand{}
	}
	return c
}

func (s *Server) changeThreadAs(input object, caller *queueCaller) (object, error) {
	c := s.prepareSidebarCommand(input, caller)
	if c.continuation != nil {
		if err := c.checkContinuationTarget(s); err != nil {
			return nil, err
		}
	}
	queueCommand := c.continuation != nil || c.retry != nil || c.rollback != nil || c.provider != nil || c.control != nil || c.op == "queue.resume" || strings.HasPrefix(c.op, "queued-run.")
	if queueCommand {
		lock := s.lockQueue(c.thread)
		defer lock.Unlock()
	}
	return s.applySidebarCommand(c, input)
}

func (s *Server) applySidebarCommand(c sidebarCommand, input object) (object, error) {
	if c.control != nil {
		s.mu.Lock()
		if t := s.runs[c.thread]; t != nil {
			c.control.live = t.id
		}
		s.mu.Unlock()
	}
	if c.op == "queued-run.edit" {
		c.edit = &queuedEdit{server: s}
	}
	conn, err := s.db.Conn(s.ctx)
	if err != nil {
		return nil, err
	}
	// Reserve the server's command connection across planning and commit. Maintenance
	// can finish its own transaction while the event batch waits for the write lock.
	var files *attachmentClaim
	if c.edit != nil && input["attachments"] != nil {
		files, err = s.prepareQueueAttachments(conn, input)
		if err != nil {
			conn.Close()
			return nil, err
		}
	}
	result, changed, err := s.planAndCommitSidebar(conn, c, input)
	if files != nil {
		files.finishEdit(changed, err)
	}
	conn.Close()
	if err == nil && changed && c.op == "thread.runtime-mode.set" && s.policy.modeCeiling() != "" {
		err = s.deliverQueuedTurn(c.thread, queueStart{})
	}
	if err == nil && (c.op == "queue.resume" || c.op == "queued-run.start") {
		err = s.deliverQueuedTurn(c.thread, queueStart{user: true, selected: rawString(input, "runId")})
	}
	if err == nil && c.control != nil && (c.control.effect != nil || c.control.stopTasks != nil || c.control.subagent != nil) {
		select {
		case s.effectWake <- struct{}{}:
		default:
		}
	}
	if err == nil && changed && (c.op == "notification.delivery.accept" || c.control != nil || c.rollback != nil || c.op == "queued-run.cancel") {
		s.requestTaskWakes()
	}
	if err != nil || !changed {
		return result, err
	}
	if c.op == "thread.tool-overrides.set" {
		s.mcpThreads.interruptGatewayStreams(c.thread)
	}
	if c.continuation != nil {
		s.wakeEffects()
		if c.continuation.parent != "" {
			s.signalStream("thread/"+c.continuation.parent, false)
		}
	}
	if c.retry != nil {
		c.retry.start(s, c)
	}
	if c.control != nil && c.control.cancelStart {
		s.interruptTurn(c.thread, c.control.target, true)
	}
	s.signalStream("shell", false)
	s.signalStream("thread/"+c.thread, false)
	c.control.notifyChildren(s)
	if c.control != nil && c.control.checkpoint != nil || c.steer != nil || c.rollback != nil || c.provider != nil || c.op == "thread.settle" || c.op == "thread.auto-settle" || c.edit != nil && len(c.edit.dropped) > 0 || c.guest != nil && len(c.guest.released) > 0 {
		select {
		case s.effectWake <- struct{}{}:
		default:
		}
	}
	switch c.op {
	case "thread.pull-request.watch":
		if input["watching"] == true {
			s.pullReports.request(storedPullKey(input))
		}
		s.settlement.wakeThread(c.thread)
	case "thread.pull-request.link", "thread.pull-request.unlink", "thread.pull-request.sync":
		s.requestThreadPulls(c.thread, false)
		fallthrough
	case "thread.pull-request-link.sync":
		s.settlement.wakeThread(c.thread)
	case "thread.settle", "thread.auto-settle":
		s.requestThreadPulls(c.thread, true)
		s.afterSettlement(c.thread)
		s.settlement.wakeFull()
	}
	return result, nil
}

func (s *Server) planAndCommitSidebar(conn *sql.Conn, c sidebarCommand, input object) (object, bool, error) {
	read, err := conn.BeginTx(s.ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, false, err
	}
	defer read.Rollback()
	if replay, err := c.replay(read); err != nil || replay != nil {
		return replay, false, err
	}
	seq, err := threadSequence(read, c.thread)
	if err != nil {
		return nil, false, err
	}
	ts := now()
	changes, err := c.changes(read, input, ts)
	var rejection *rpcFailure
	if err != nil && !errors.As(err, &rejection) {
		return nil, false, err
	}
	if err = read.Commit(); err != nil {
		return nil, false, err
	}
	tx, err := conn.BeginTx(s.ctx, nil)
	if err != nil {
		if len(changes) == 0 && rejection == nil {
			return nil, false, c.writeFailure("receipt", "", err, 0)
		}
		cause := namedCause("EventSinkWriteError", fmt.Sprintf("Failed to write %d orchestration V2 event(s).", len(changes)), sqliteFailure(err))
		return nil, false, c.failure(c.dispatchCause(cause), databaseErrorDetail(err))
	}
	defer tx.Rollback()
	if c.mcp != nil {
		if err := c.mcp.checkWrite(tx, input); err != nil {
			return nil, false, err
		}
	}
	if rejection != nil {
		result, err := c.reject(tx, ts, seq, asObject(rejection.value["cause"]), rawString(rejection.value, "detail"))
		return result, false, err
	}
	if err := c.checkPlannedModes(tx, s.policy, changes); err != nil {
		return nil, false, err
	}
	result, err := c.commitChanges(tx, changes, ts, seq)
	return result, len(changes) > 0, err
}

func (c sidebarCommand) commitChanges(tx *sql.Tx, changes []threadChange, ts string, seq int64) (object, error) {
	result, err := c.recordChanges(tx, changes, ts, seq)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return result, nil
}

func (c sidebarCommand) applyChangeBatch(tx *sql.Tx, changes []threadChange, ts string, seq int64) (int64, error) {
	return c.applyChangeGroups(tx, []threadChangeGroup{{c, changes}}, ts, seq, len(changes))
}

// A single command may append events to several thread streams before projecting them.
type threadChangeGroup struct {
	command sidebarCommand
	changes []threadChange
}

func (c sidebarCommand) applyChangeGroups(tx *sql.Tx, groups []threadChangeGroup, ts string, seq int64, count int) (int64, error) {
	var err error
	var kind string
	for _, group := range groups {
		for _, change := range group.changes {
			kind = change.kind
			seq, err = change.append(tx, group.command, c.id)
			if err != nil {
				return 0, c.writeFailure("event", kind, err, count)
			}
		}
	}
	for _, group := range groups {
		for _, change := range group.changes {
			if err = change.project(tx, group.command); err != nil {
				return 0, c.writeFailure("projection", change.kind, err, count)
			}
		}
	}
	if count > 0 {
		if err = advanceThreadProjection(tx, seq, ts); err != nil {
			return 0, c.writeFailure("projection", kind, err, count)
		}
	}
	return seq, nil
}

func (c sidebarCommand) recordChanges(tx *sql.Tx, changes []threadChange, ts string, seq int64) (object, error) {
	seq, err := c.applyChangeBatch(tx, changes, ts, seq)
	if err != nil {
		return nil, err
	}
	var kind string
	if len(changes) > 0 {
		kind = changes[len(changes)-1].kind
	}
	for _, v := range changes {
		if v.kind == "thread.metadata-updated" && asObject(v.payload["titleRegeneration"])["requestId"] == c.id {
			request := object{"type": "thread-title.generate", "kind": object{"type": "regenerate"}}
			if err := enqueueLocalEffect(tx, c, "thread-title.generate", request, "", ts); err != nil {
				return nil, c.writeFailure("outbox", v.kind, err, len(changes))
			}
		}
		if v.kind == "provider-session.detached" {
			if err = enqueueSessionDetach(tx, c, v.payload); err != nil {
				return nil, c.writeFailure("outbox", v.kind, err, len(changes))
			}
		}
	}
	if c.steer != nil && c.steer.effect != nil {
		req := c.steer.effect
		if err = enqueueLocalEffect(tx, c, rawString(req, "type"), req, ":"+rawString(req, "providerTurnId"), ts); err != nil {
			return nil, c.writeFailure("outbox", "", err, 0)
		}
	}
	if c.rollback != nil && c.rollback.effect != nil {
		req := c.rollback.effect
		if err = enqueueLocalEffect(tx, c, rawString(req, "type"), req, ":"+rawString(req, "providerThreadId")+":"+rawString(req, "checkpointId"), ts); err != nil {
			return nil, c.writeFailure("outbox", kind, err, len(changes))
		}
	}
	if c.provider != nil && c.provider.apply != nil {
		if err = enqueueProviderEffect(tx, c, c.provider.apply, "", ts); err != nil {
			return nil, c.writeFailure("outbox", kind, err, len(changes))
		}
	}
	if next := c.continuation; next != nil && next.start != nil {
		rid := rawString(next.start, "id")
		if _, err = tx.Exec("UPDATE orchestration_v2_projection_threads SET active_provider_thread_id=?1,payload_json=json_set(payload_json,'$.activeProviderThreadId',?1) WHERE thread_id=?2", next.start["providerThreadId"], c.thread); err != nil {
			return nil, c.writeFailure("projection", kind, err, len(changes))
		}
		if err = enqueueLocalEffect(tx, c, "provider-turn.start", object{"type": "provider-turn.start", "runId": rid}, ":"+rid, ts); err != nil {
			return nil, c.writeFailure("outbox", kind, err, len(changes))
		}
	}
	if c.control != nil {
		if err = c.saveRunControl(tx, ts); err != nil {
			return nil, c.writeFailure("outbox", kind, err, len(changes))
		}
	}
	if c.edit != nil && len(c.edit.dropped) > 0 {
		if err := c.enqueueAttachmentCleanup(tx); err != nil {
			return nil, c.writeFailure("outbox", kind, err, len(changes))
		}
	}
	if c.guest != nil {
		if err = c.enqueueGuestCleanup(tx, c.guest.released, ts); err != nil {
			return nil, c.writeFailure("outbox", kind, err, len(changes))
		}
	}
	if err = c.accept(tx, ts, seq, kind, len(changes)); err != nil {
		return nil, err
	}
	if c.control != nil && c.control.cancelStart {
		_, err = tx.Exec(`UPDATE orchestration_v2_effect_outbox SET status='cancelled',lease_owner=NULL,completed_at=?,updated_at=?,last_error=? WHERE thread_id=? AND status IN ('pending','running') AND effect_type IN ('provider-turn.start','provider-turn.restart')`, ts, ts, "Run "+c.control.target+" was interrupted before its provider turn started.", c.thread)
		if err != nil {
			return nil, c.writeFailure("cancel-unsettled", kind, err, len(changes))
		}
	}
	return object{"sequence": seq}, nil
}

func (c sidebarCommand) accept(tx *sql.Tx, ts string, seq int64, kind string, count int) error {
	inserted, err := c.receipt(tx, ts, seq, nil)
	if err != nil {
		return c.writeFailure("receipt", kind, err, count)
	}
	if !inserted {
		if kind != "" {
			return receiptConflictDefect("Command receipt " + c.id + " disappeared during its transaction.")
		}
		detail := "Conflicting receipt is not a thread command receipt."
		return c.failure(c.dispatchCause(detail), detail)
	}
	return nil
}

type projectionSchemaError struct {
	schema string
	raw    []byte
}

func (e *projectionSchemaError) Error() string { return "invalid stored " + e.schema }
func (e *projectionSchemaError) detail() string {
	var v any
	if json.Unmarshal(e.raw, &v) != nil {
		return "Expected a valid JSON string"
	}
	return settingShapeError(storageContracts.Roots[e.schema], v, "").Error()
}

func (c sidebarCommand) schemaFailure(err *projectionSchemaError, collection bool) error {
	detail := err.detail()
	cause := projectionSchemaCause(c.thread, detail, collection)
	if c.guest != nil && !collection {
		// Guest commands read the root through the thread-records API.
		read := asObject(cause["cause"])
		cause["cause"] = namedCause("ProjectionStoreReadError", rawString(read, "message"), read)
	}
	return c.failure(cause, detail)
}
func projectionSchemaCause(id, detail string, collection bool) object {
	message := "Failed to read orchestration projection for thread " + id + "."
	read := namedCause("ProjectionStoreReadError", message, namedCause("SchemaError", detail, nil))
	// Collection reads wrap the row decode at the projection and records boundaries.
	if collection {
		read = namedCause("ProjectionStoreReadError", message, namedCause("ProjectionStoreReadError", message, read))
	}

	return threadProjectionCause(id, read)
}
