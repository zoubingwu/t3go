package server

import (
	"database/sql"
	"errors"
	"fmt"
	"hash/maphash"
	"maps"
	"reflect"
	"slices"
	"sync"

	"github.com/google/uuid"
)

func (s *Server) lockQueue(id string) *sync.Mutex {
	lock := &s.queueLocks[maphash.String(gitSlotSeed, id)%uint64(len(s.queueLocks))]
	lock.Lock()
	return lock
}

type queueStart struct {
	selected, ended   string
	user, latestEnded bool
}

func (s *Server) advanceAfterRun(id string, start queueStart) error {
	if err := s.reconcileUnreadSteers(id, start.ended); err != nil {
		return err
	}
	return s.deliverQueuedTurn(id, start)
}

// Claim the next run on the command writer so a concurrent send sees the new owner.
func (s *Server) deliverQueuedTurn(id string, start queueStart) error {
	tx, err := s.db.BeginTx(s.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var ready bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_runs WHERE thread_id=?1 AND status='queued' AND json_extract(payload_json,'$.queueHeld') IS NOT 1)
 AND NOT EXISTS(SELECT 1 FROM orchestration_v2_projection_runs WHERE thread_id=?1 AND status IN ('preparing','starting','running','waiting'))`, id).Scan(&ready); err != nil || !ready {
		return err
	}
	thread, err := threadRow(tx, id)
	if err != nil {
		return err
	}
	if handoffWriteRefusal(asObject(thread["handoff"])) != "" || thread["archivedAt"] != nil || thread["deletedAt"] != nil || modeAbove(rawString(thread, "runtimeMode"), s.policy.modeCeiling()) {
		return nil
	}
	runs, msgs, err := queueInputs(tx, id)
	if err != nil {
		return err
	}
	latest, queued := latestAndQueuedRuns(runs)
	if latest["status"] == "waiting" {
		return nil
	}
	var next object
	for _, r := range queueDeliveryOrder(slices.Clone(queued), msgs) {
		if r["queueHeld"] != true && (start.selected == "" || r["id"] == start.selected) {
			next = r
			break
		}
	}
	if next == nil {
		return nil
	}
	msg := msgs[rawString(next, "userMessageId")]
	model := queuedModel(thread, next, msg)
	ts := now()
	instance := rawString(model, "instanceId")
	failure, limited, err := queueFailure(tx, id, runs, instance, ts, start.user)
	if err != nil || limited {
		return err
	}
	ended := start.latestEnded || (start.ended != "" && start.ended == latest["id"])
	providerFailed := ended && latest["providerInstanceId"] == instance && failure["class"] != nil && failure["class"] != "validation_error"
	settings, err := s.runtimeSettings()
	if err != nil {
		return err
	}
	holdQueue := func() error {
		for _, r := range queued {
			r["queueHeld"] = true
			change := threadChange{"run.updated", ts, r, changeMeta(r["id"], nil, r["providerInstanceId"], nil), nil}
			if err = storeSystemThreadChange(tx, id, change); err != nil {
				return err
			}
		}
		if err = tx.Commit(); err == nil {
			s.notify("thread/" + id)
			s.notify("shell")
		}
		return err
	}
	if ended && pendingWorkspace(thread, latest) || providerFailed || !projectProviderEnabled(settings, rawString(thread, "projectId"), instance) {
		return holdQueue()
	}
	if driver := configuredProvider(settings, instance).driver; !supportsConversation(driver) {
		return nil
	}
	execution, provider, err := queuedExecution(tx, id, next)
	if err != nil {
		return err
	}
	complete := execution.node != nil && execution.attempt != nil && provider != nil && msg != nil
	if scope := execution.node["checkpointScopeId"]; complete && scope != nil {
		err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_checkpoint_scopes WHERE thread_id=? AND scope_id=?)", id, scope).Scan(&complete)
		if err != nil {
			return err
		}
	}
	if !complete {
		return s.failIncompleteQueue(tx, id, next, execution, provider, ts)
	}
	if err := s.prepareQueueDelivery(tx, thread, next, msg, model, execution, provider, settings, ts); err != nil {
		if errors.Is(err, errHoldProviderSwitch) {
			return holdQueue()
		}
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.wakeEffects()
	s.notify("thread/" + id)
	s.notify("shell")
	return nil
}

func storeSystemThreadChange(tx *sql.Tx, thread string, v threadChange) error {
	if v.kind == "turn-item.updated" {
		if err := positionUpdatedItem(tx, thread, v.payload); err != nil {
			return err
		}
	}
	prefix := "event:thread:" + launchIDPart(thread)
	if v.kind == "provider-session.attached" || v.kind == "provider-session.updated" {
		prefix += ":provider-session:" + launchIDPart(rawString(v.payload, "id"))
	}
	_, err := appendThreadEvent(tx, prefix+":"+uuid.NewString(), thread, "", v.kind, v.at, v.payload, v.meta)
	if err != nil {
		return err
	}
	return v.project(tx, sidebarCommand{thread: thread})
}

func (s *Server) prepareQueueDelivery(tx *sql.Tx, thread, run, msg, model object, execution *preparedRun, provider, settings object, ts string) error {
	id, rid := rawString(thread, "id"), rawString(run, "id")
	target := rawString(model, "instanceId")
	driver := configuredProvider(settings, target).driver
	plan := turn{s: s, thread: thread, run: maps.Clone(run), selection: model, driver: driver, messageOrigin: messageOrigin(msg)}
	plan.run["providerInstanceId"] = target
	provider, handoff, detach, err := plan.queuedTurnProvider(tx, provider, settings, msg, ts)
	if err != nil {
		return err
	}
	if provider["driver"] != driver {
		return fmt.Errorf("queued run %s requires driver %s", rid, driver)
	}
	if err := advanceQueuedOrdinal(tx, id, run); err != nil {
		return err
	}
	pID := provider["id"]
	cwd, err := turnWorkspace(tx, thread)
	if err != nil {
		return err
	}
	meta := changeMeta(rid, run["rootNodeId"], model["instanceId"], nil)
	var changes []threadChange
	if !reflect.DeepEqual(thread["modelSelection"], model) {
		kind := "thread.model-selection-updated"
		if thread["providerInstanceId"] != target {
			kind = "thread.provider-switched"
		}
		thread["modelSelection"], thread["providerInstanceId"], thread["updatedAt"] = model, model["instanceId"], ts
		changes = append(changes, threadChange{kind, ts, thread, changeMeta(nil, nil, model["instanceId"], nil), thread})
	}
	if handoff != nil {
		changes = append(changes, threadChange{"context-transfer.created", ts, handoff.transfer, meta, nil}, threadChange{"context-handoff.updated", ts, handoff.record, meta, nil}, threadChange{"turn-item.updated", ts, handoff.item, meta, nil})
		run["contextHandoffId"] = handoff.record["id"]
	}
	changes = append(changes, detach...)
	scopeID := "checkpoint-scope:thread:" + launchIDPart(id) + ":name:root"
	var reusable bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_checkpoint_scopes scope JOIN orchestration_v2_projection_nodes n ON n.node_id=? WHERE scope.scope_id=json_extract(n.payload_json,'$.checkpointScopeId') AND json_extract(scope.payload_json,'$.cwd')=?)`, run["rootNodeId"], cwd).Scan(&reusable); err != nil {
		return err
	}
	execution.node["checkpointScopeId"] = scopeID
	changeIdentity := !reusable || pID != run["providerThreadId"] || model["instanceId"] != run["providerInstanceId"]
	execution.node["providerThreadId"], execution.attempt["providerThreadId"], execution.attempt["providerInstanceId"] = pID, pID, model["instanceId"]
	if changeIdentity {
		changes = append(changes, threadChange{"checkpoint-scope.created", ts, rootCheckpointScope(execution.node, cwd, ts), meta, nil}, threadChange{"node.updated", ts, execution.node, meta, nil}, threadChange{"run-attempt.updated", ts, execution.attempt, meta, nil})
	}
	if provider["firstRunOrdinal"] == nil {
		provider["firstRunOrdinal"] = run["ordinal"]
	}
	provider["lastRunOrdinal"], provider["updatedAt"] = run["ordinal"], ts
	if provider["status"] != "error" {
		provider["status"] = "not_loaded"
	}
	if provider["providerSessionId"] == nil {
		provider["providerSessionId"] = newProviderSessionID(rawString(provider, "driver"), rawString(model, "instanceId"), id)
	}
	changes = append(changes, threadChange{"provider-thread.updated", ts, provider, changeMeta(nil, nil, model["instanceId"], nil), nil})
	item, err := queuedTurnItem(tx, id, run, msg, pID, ts)
	if err != nil {
		return err
	}
	if msg["delegatedCompletion"] != nil {
		if err := stampTaskWork(tx, id, run); err != nil {
			return err
		}
	}
	run["modelSelection"], run["providerInstanceId"], run["providerThreadId"] = model, model["instanceId"], pID
	run["status"], run["startedAt"], run["queuePosition"] = "starting", nil, nil
	changes = append(changes, threadChange{"turn-item.updated", ts, item, meta, nil}, threadChange{"run.updated", ts, maps.Clone(run), meta, nil})
	for _, v := range changes {
		if err = storeSystemThreadChange(tx, id, v); err != nil {
			return err
		}
	}
	command := "command:system:start-queued:" + rid
	suffix := ":" + rid + ":event:thread:" + launchIDPart(id) + ":command:" + launchIDPart(command) + ":" + uuid.NewString()
	return enqueueLocalEffect(tx, sidebarCommand{id: command, thread: id}, "provider-turn.start", object{"type": "provider-turn.start", "runId": rid}, suffix, ts)
}

// The run can already be visible as starting while an older steering or
// checkpoint effect still owns the provider. Start only after the outbox claim.
func (s *Server) startQueuedEffect(id, threadID, runID string) (bool, error) {
	lock := s.lockQueue(threadID)
	defer lock.Unlock()
	tx, err := s.exportReaders.BeginTx(s.ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	runs, err := storedObjects(tx, "OrchestrationV2RunJson", "SELECT payload_json FROM orchestration_v2_projection_runs WHERE thread_id=? AND run_id=? AND status='starting'", threadID, runID)
	if err != nil || len(runs) == 0 {
		return false, err
	}
	run := runs[0]
	thread, err := threadRow(tx, threadID)
	if err != nil {
		return false, err
	}
	execution, provider, err := queuedExecution(tx, threadID, run)
	if err != nil {
		return false, err
	}
	messages, err := storedObjects(tx, "OrchestrationV2ConversationMessageJson", "SELECT payload_json FROM orchestration_v2_projection_messages WHERE thread_id=? AND message_id=?", threadID, run["userMessageId"])
	if err != nil {
		return false, err
	}
	if len(messages) == 0 || execution.node == nil || execution.attempt == nil || provider == nil {
		return false, fmt.Errorf("queued run %s is missing message or execution state", runID)
	}
	msg := messages[0]
	cwd, err := turnWorkspace(tx, thread)
	if err != nil {
		return false, err
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	t := s.restoreTurn(thread, run, provider, msg, execution, cwd)
	t.startEffect = id
	s.startTurn(t, rawString(msg, "text"), nil)
	return true, nil
}

func (s *Server) restoreTurn(thread, run, provider, msg object, execution *preparedRun, cwd string) *turn {
	model := asObject(run["modelSelection"])
	thread["activeProviderThreadId"] = provider["id"]
	t := &turn{driver: rawString(provider, "driver"), s: s, thread: thread, selection: model, run: run, cwd: cwd, messageOrigin: messageOrigin(msg), messageContext: asObject(msg["context"]), attachments: arrayField(msg, "attachments"), native: rawString(asObject(provider["nativeThreadRef"]), "nativeId"), prepared: execution}
	if run["freshContext"] == true {
		t.native = ""
	}
	return t
}

func advanceQueuedOrdinal(tx *sql.Tx, id string, run object) error {
	var ahead int
	if err := tx.QueryRow(`SELECT coalesce(max(ordinal),0) FROM orchestration_v2_projection_runs WHERE thread_id=?1 AND ordinal>?2 AND status!='queued' AND EXISTS(SELECT 1 FROM orchestration_v2_projection_turn_items i WHERE i.run_id=orchestration_v2_projection_runs.run_id AND i.type IN ('user_message','notification'))`, id, run["ordinal"]).Scan(&ahead); err != nil {
		return err
	}
	if ahead > 0 {
		var ordinal int
		if err := tx.QueryRow("SELECT max(ordinal)+1 FROM orchestration_v2_projection_runs WHERE thread_id=?", id).Scan(&ordinal); err != nil {
			return err
		}
		run["ordinal"] = ordinal
		if err := storeRun(tx, run); err != nil {
			return err
		}
	}
	return nil
}
func queuedTurnItem(tx *sql.Tx, id string, run, msg object, pID any, ts string) (object, error) {
	rid := rawString(run, "id")
	items, err := storedObjects(tx, "OrchestrationV2TurnItemJson", "SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND run_id=? AND type='user_message' AND json_extract(payload_json,'$.messageId')=? ORDER BY ordinal LIMIT 1", id, rid, msg["id"])
	if err != nil {
		return nil, err
	}
	item := object{"id": "turn-item:message:" + launchIDPart(rawString(msg, "id")), "threadId": id, "runId": rid, "nodeId": run["rootNodeId"], "type": "user_message", "createdBy": msg["createdBy"], "creationSource": msg["creationSource"], "text": msg["text"], "attachments": msg["attachments"], "messageId": msg["id"], "title": nil, "nativeItemRef": nil, "parentItemId": nil, "providerTurnId": nil}
	if len(items) > 0 {
		item = items[0]
	} else {
		for _, k := range []string{"context", "scheduledTaskId", "senderThreadId", "linkedSender", "idleCompaction"} {
			if msg[k] != nil {
				item[k] = msg[k]
			}
		}
	}
	if run["freshContext"] == true {
		item["freshContext"] = true
	}
	item["providerThreadId"], item["status"], item["inputIntent"] = pID, "completed", "queued_turn"
	item["startedAt"], item["completedAt"], item["updatedAt"] = ts, ts, ts
	applyNotificationItem(item, asObject(msg["notification"]))
	return item, nil
}
