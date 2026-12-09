package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"t3go/internal/codex"
	"time"
)

// The caller holds the queue lock through commit and delivery of the control request.
func (c sidebarCommand) stopQueue(tx *sql.Tx, thread, input object, ts string) ([]threadChange, string, error) {
	var tasks, items []object
	var work interruptWork
	if c.op == "thread.stop" {
		var err error
		work.shellWork = &shellWork{}
		work.providers, err = storedObjects(tx, "OrchestrationV2ProviderThreadJson", taskProvidersSQL, c.thread)
		if err != nil {
			return nil, "", err
		}
		items, err = storedObjects(tx, "OrchestrationV2TurnItemJson", stopWorkItemsSQL, c.thread)
		if err != nil {
			return nil, "", err
		}
		work.items = items
		tasks, err = storedObjects(tx, "OrchestrationV2SubagentJson", taskListSQL, c.thread)
		if err != nil {
			return nil, "", err
		}
		if thread["deletedAt"] != nil {
			_, err = storedObjects(tx, "OrchestrationV2RunJson", taskRunsSQL, c.thread)
			return nil, "", err
		}
	} else {
		groups, err := loadShellWork(tx, []object{thread})
		if err != nil {
			return nil, "", err
		}
		work.shellWork = groups[c.thread]
	}
	runs, msgs, err := readQueueRows(tx, c.thread)
	if err != nil {
		return nil, "", err
	}
	latest, queue := latestAndQueuedRuns(runs)
	work.runs = runs
	work.liveProvider = rawString(recordWithField(runs, "id", c.control.live), "providerThreadId")
	var last, active object
	for _, run := range runs {
		if run["status"] != "queued" {
			last = run
		}
		if interruptibleStart(run) {
			active = run
		}
	}
	background := last != nil && active == nil && len(work.pending(object{"latestRunId": last["id"], "activeProviderThreadId": thread["activeProviderThreadId"], "status": last["status"]})) > 0
	target := recordWithField(runs, "id", input["runId"])
	if c.op == "thread.stop" {
		target = active
		if target == nil && background {
			target = last
		}
	}
	changes, detail, err := c.interruptChanges(tx, target, input, ts, background && target != nil && target["id"] == last["id"], work)
	if err != nil {
		return nil, "", err
	}
	if detail != "" {
		if c.op == "run.interrupt" {
			return nil, detail, nil
		}
		changes = nil
		reached := []object{target}
		if latest != nil && !interruptibleStart(latest) && latest["id"] != target["id"] {
			reached = append(reached, latest)
		}
		for _, r := range reached {
			if r["rootNodeId"] == nil || r["providerThreadId"] == nil {
				continue
			}
			var marked bool
			err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND run_id=? AND type='run_interrupt_request')", c.thread, r["id"]).Scan(&marked)
			if err != nil {
				return nil, "", err
			}
			if !marked {
				changes = append(changes, c.stopMarker(r, input, ts, nil))
			}
		}
		if target == nil {
			stale, err := c.staleNative(tx, ts)
			if err != nil {
				return nil, "", err
			}
			changes = append(changes, stale...)
		}
		// The fallback holds all outstanding deliveries without stopping a selected cohort.
		target = nil
	}
	if c.op == "run.interrupt" && input["holdQueue"] != true {
		tail, detail, err := c.endStopCohorts(tx, thread, runs, msgs, changes, target, input, ts)
		return append(tail, c.control.settled...), detail, err
	}
	stopTasks := c.op == "run.interrupt"
	if c.op == "thread.stop" && input["stopDelegatedTasks"] != false {
		stopTasks = slices.ContainsFunc(tasks, func(t object) bool {
			return t["origin"] == "app_owned" && (t["childThreadId"] != nil || t["remoteChild"] != nil)
		})
	}
	if stopTasks {
		c.control.stopTasks = object{"type": "delegated-tasks.stop"}
		if input["reason"] != nil {
			c.control.stopTasks["reason"] = input["reason"]
		}
	}
	recovery, err := c.stopLimitRecovery(tx, thread, latest, ts)
	if err != nil {
		return nil, "", err
	}
	if recovery != nil {
		thread = recovery.payload
		changes = append(changes, *recovery)
	}
	for _, r := range queue {
		m := msgs[rawString(r, "userMessageId")]
		if m["createdBy"] == "agent" && m["creationSource"] == "provider" && m["notification"] != nil && m["delegatedCompletion"] == nil {
			updates, detail, err := c.cancelQueue(tx, thread, object{"runId": r["id"]})
			if err != nil || detail != "" {
				return nil, detail, err
			}
			changes = append(changes, updates...)
		} else if r["queueHeld"] != true {
			r["queueHeld"] = true
			changes = append(changes, threadChange{"run.updated", ts, r, changeMeta(r["id"], nil, r["providerInstanceId"], nil), nil})
		}
	}
	if update := stopWatches(thread, ts); update != nil {
		changes = append(changes, *update)
	}
	changes, detail, err = c.endStopCohorts(tx, thread, runs, msgs, changes, target, input, ts)
	if err != nil || detail != "" {
		return nil, detail, err
	}
	links, err := storedObjects(tx, "OrchestrationV2TurnItemJson", `SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND type='link_request' AND status='waiting' ORDER BY ordinal,turn_item_id`, c.thread)
	if err != nil {
		return nil, "", err
	}
	settle := threadSettlement{changes: changes}
	for _, p := range links {
		if p["linkStatus"] == "pending" {
			p["linkStatus"] = "cancelled"
			settle.cancelItem(p, ts)
		}
	}
	changes = append(settle.changes, c.control.settled...)
	repairs, err := c.cancelIdleOrphans(tx, changes, ts, tasks, items)
	if err != nil && c.op == "thread.stop" {
		return nil, "", err
	}
	// An unreadable child must not prevent an explicit run interrupt from committing.
	return append(changes, repairs...), "", nil
}

func (c sidebarCommand) stopMarker(run, input object, ts string, turnID any) threadChange {
	reason := input["reason"]
	if reason == nil {
		reason = "Stopped by user"
	}
	item := object{
		"id": "turn-item:run:" + launchIDPart(rawString(run, "id")) + ":signal:interrupt-request", "threadId": c.thread, "runId": run["id"], "nodeId": run["rootNodeId"],
		"providerThreadId": run["providerThreadId"], "providerTurnId": turnID, "nativeItemRef": nil, "parentItemId": nil, "status": "completed",
		"title": "Interrupt requested", "startedAt": ts, "completedAt": ts, "updatedAt": ts, "type": "run_interrupt_request", "message": reason,
	}
	return threadChange{"turn-item.updated", ts, item, changeMeta(run["id"], run["rootNodeId"], run["providerInstanceId"], nil), nil}
}

func (c sidebarCommand) enqueueInterrupt(tx *sql.Tx, item object, ts string) error {
	turnID := rawString(item, "providerTurnId")
	id := "effect:" + c.id + ":provider-turn.interrupt:" + turnID
	_, err := tx.Exec(`INSERT INTO orchestration_v2_effect_outbox(effect_id,command_id,thread_id,effect_type,payload_json,status,attempt_count,available_at,created_at,updated_at)
 SELECT ?,?,?,'provider-turn.interrupt',json_object('type','provider-turn.interrupt','providerSessionId',provider_session_id,'providerThreadId',provider_thread_id,'providerTurnId',?),'pending',0,?,?,?
 FROM orchestration_v2_projection_provider_threads WHERE provider_thread_id=? AND thread_id=? AND provider_session_id IS NOT NULL`, id, c.id, c.thread, turnID, ts, ts, ts, item["providerThreadId"], c.thread)
	return err
}

var errTurnInterrupted = errors.New("Codex turn interrupted")

func (s *Server) interruptTurn(thread, run string, beforeStart bool) bool {
	s.mu.Lock()
	t := s.runs[thread]
	if t == nil || t.id != run {
		s.mu.Unlock()
		return false
	}
	select {
	case <-t.stopRequested:
	default:
		close(t.stopRequested)
	}
	interrupt := t.interrupt
	waiting := t.awaitingCodexStart
	if waiting && t.startStopTimer == nil {
		t.startStopTimer = time.AfterFunc(10*time.Second, t.cancel)
	}
	s.mu.Unlock()
	if waiting {
		if interrupt != nil && interrupt() != nil {
			t.cancel()
		}
		return true
	}
	if beforeStart || interrupt == nil || interrupt() != nil {
		t.cancel()
	}
	return true
}

func (t *turn) saveInterruptResult(tx *sql.Tx) error {
	if t.run["rootNodeId"] == nil || t.run["providerThreadId"] == nil {
		return nil
	}
	var reason sql.NullString
	if err := tx.QueryRow(`SELECT (SELECT json_extract(payload_json,'$.message') FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND run_id=? AND type='run_interrupt_request' LIMIT 1)`, t.thread["id"], t.run["id"]).Scan(&reason); err != nil {
		return err
	}
	var rootTurnID any
	if err := tx.QueryRow(`SELECT (SELECT provider_turn_id FROM orchestration_v2_projection_nodes WHERE node_id=? AND thread_id=?)`, t.run["rootNodeId"], t.thread["id"]).Scan(&rootTurnID); err != nil {
		return err
	}
	msg := "Stopped by the provider"
	if reason.Valid {
		msg = reason.String
	}
	prefix := "turn-item:run:" + launchIDPart(rawString(t.run, "id")) + ":signal:interrupt-"
	ts := now()
	item := object{
		"id": prefix + "result", "type": "run_interrupt_result", "threadId": t.thread["id"], "runId": t.run["id"], "nodeId": t.run["rootNodeId"], "providerThreadId": t.run["providerThreadId"], "providerTurnId": rootTurnID,
		"nativeItemRef": nil, "parentItemId": prefix + "request", "status": "interrupted", "title": "Interrupted", "message": msg, "startedAt": ts, "completedAt": ts, "updatedAt": ts,
	}
	return storeSystemThreadChange(tx, rawString(t.thread, "id"), threadChange{"turn-item.updated", ts, item, changeMeta(t.run["id"], t.run["rootNodeId"], t.run["providerInstanceId"], nil), nil})
}

// The RPC response acknowledges receipt. Only the later terminal event ends the turn.
func (s *Server) watchInterrupt(ctx context.Context, thread, providerTurn string) {
	s.jobs.Go(func() {
		select {
		case <-ctx.Done():
			return
		case <-time.After(10 * time.Second):
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err == nil {
			defer tx.Rollback()
			err = s.finishInterrupt(tx, thread, providerTurn, true, nil)
			if err == nil {
				err = tx.Commit()
			}
		}
		if err == nil {
			s.signalStream("thread/"+thread, false)
			s.signalStream("shell", false)
		} else if ctx.Err() == nil {
			fmt.Fprintln(os.Stderr, "record Codex interrupt timeout:", err)
		}
	})
}

func isInterruptFailure(err error) bool {
	_, ok := errors.AsType[*codex.InterruptError](err)
	return ok
}

func (s *Server) finishProviderControl(tx *sql.Tx, thread, providerTurn string, problem error, control *runControl) error {
	if reject, ok := errors.AsType[*codex.InterruptError](problem); ok {
		message := strings.ToLower(reject.Message)
		if !strings.Contains(message, "is not active") && !strings.Contains(message, "hard teardown is already in progress") && !strings.Contains(message, "treating as already interrupted") && !strings.Contains(message, "treating as already stopped") {
			ts := time.Now()
			_, err := tx.Exec(`UPDATE orchestration_v2_effect_outbox SET status='pending',lease_owner=NULL,available_at=?,updated_at=?,last_error=? WHERE thread_id=? AND effect_type='provider-turn.interrupt' AND status='running' AND json_type(payload_json,'$.subagent') IS NULL AND json_extract(payload_json,'$.providerTurnId')=?`, iso(ts.Add(100*time.Millisecond)), iso(ts), reject.Error(), thread, providerTurn)
			return err
		}
	}
	return s.finishInterrupt(tx, thread, providerTurn, false, control)
}

func (s *Server) finishInterrupt(tx *sql.Tx, thread, providerTurn string, timedOut bool, control *runControl) error {
	var effectID string
	err := tx.QueryRow(`SELECT effect_id FROM orchestration_v2_effect_outbox WHERE thread_id=? AND effect_type='provider-turn.interrupt' AND status='running' AND json_type(payload_json,'$.subagent') IS NULL AND json_extract(payload_json,'$.providerTurnId')=? ORDER BY rowid LIMIT 1`, thread, providerTurn).Scan(&effectID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	ts := now()
	c := sidebarCommand{id: effectID + ":background-work-settled", thread: thread, op: "thread.background-work.settle"}
	var changes []threadChange
	if timedOut {
		c.id, c.op = effectID+":unresponsive", "thread.interrupt.unresponsive"
		items, err := storedObjects(tx, "OrchestrationV2TurnItemJson", `SELECT i.payload_json FROM orchestration_v2_projection_turn_items i WHERE i.thread_id=? AND i.type='run_interrupt_request' AND json_extract(i.payload_json,'$.providerTurnId')=? AND json_extract(i.payload_json,'$.unresponsiveAt') IS NULL AND NOT EXISTS(SELECT 1 FROM orchestration_v2_projection_turn_items result WHERE result.run_id=i.run_id AND result.type='run_interrupt_result') LIMIT 1`, thread, providerTurn)
		if err != nil {
			return err
		}
		if len(items) > 0 {
			item := items[0]
			item["updatedAt"], item["unresponsiveAt"] = ts, ts
			var instance string
			if err := tx.QueryRow("SELECT provider_instance_id FROM orchestration_v2_projection_runs WHERE thread_id=? AND run_id=?", thread, item["runId"]).Scan(&instance); err != nil {
				return err
			}
			changes = append(changes, threadChange{"turn-item.updated", ts, item, changeMeta(item["runId"], item["nodeId"], instance, nil), nil})
		}
	} else {
		c.control = control
		changes, err = c.settleStoppedTurn(tx, providerTurn, ts, "")
		if err != nil {
			return err
		}
	}
	seq, err := threadSequence(tx, thread)
	if err != nil {
		return err
	}
	if _, err = c.recordChanges(tx, changes, ts, seq); err != nil {
		return err
	}
	_, err = tx.Exec("UPDATE orchestration_v2_effect_outbox SET status='succeeded',lease_owner=NULL,completed_at=?,updated_at=? WHERE effect_id=?", ts, ts, effectID)
	return err
}

func (c sidebarCommand) stopLimitRecovery(tx *sql.Tx, thread, latest object, ts string) (*threadChange, error) {
	recovery := asObject(thread["limitRecovery"])
	changed := recovery["autoResume"] == true
	if latest["status"] == "failed" {
		failure, err := rootQueueFailure(tx, c.thread, latest)
		if err != nil {
			return nil, err
		}
		if _, ok := legacyTime(rawString(failure, "resetAt")); failure["class"] == "usage_limit" && ok && (recovery["runId"] != latest["id"] || recovery["resetAt"] != failure["resetAt"]) {
			recovery = object{"runId": latest["id"], "resetAt": failure["resetAt"], "snooze": false}
			changed = true
		}
	}
	if !changed {
		return nil, nil
	}
	r := maps.Clone(recovery)
	r["autoResume"], r["requestId"] = false, c.id
	t := maps.Clone(thread)
	t["limitRecovery"], t["updatedAt"] = r, ts
	return &threadChange{"thread.metadata-updated", ts, t, object{}, t}, nil
}

func stopWatches(thread object, ts string) *threadChange {
	links := slices.Clone(arrayField(thread, "pullRequests"))
	changed := false
	for i, v := range links {
		link := asObject(v)
		if link["watch"] != nil {
			p := maps.Clone(link)
			p["endedWatch"] = p["watch"]
			delete(p, "watch")
			links[i] = p
			changed = true
		}
	}
	if !changed {
		return nil
	}
	p := maps.Clone(thread)
	p["pullRequests"] = links
	return &threadChange{"thread.pull-request-synced", ts, p, changeMeta(nil, nil, p["providerInstanceId"], nil), p}
}

func (c sidebarCommand) endStopCohorts(tx *sql.Tx, thread object, runs []object, msgs map[string]object, changes []threadChange, target, input object, ts string) ([]threadChange, string, error) {
	tasks, err := storedObjects(tx, "OrchestrationV2SubagentJson", "SELECT payload_json FROM orchestration_v2_projection_subagents WHERE thread_id=? AND origin='app_owned' ORDER BY coalesce(started_at,''),subagent_id", c.thread)
	if err != nil {
		return nil, "", err
	}
	parent := rawString(target, "id")
	wake := asObject(msgs[rawString(target, "userMessageId")]["delegatedCompletion"])
	ids := []string{}
	add := func(id string) {
		if id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	if wake != nil {
		add(rawString(wake, "parentRunId"))
	} else {
		add(parent)
	}
	if c.op == "run.interrupt" && input["holdQueue"] != true {
		add(parent)
	} else {
		for _, r := range runs {
			if asObject(r["delegatedCompletion"])["delivery"] != nil {
				add(rawString(r, "id"))
			}
		}
		for _, t := range tasks {
			if !slices.Contains([]string{"acknowledged", "delivered", "disposed"}, rawString(asObject(t["completionDelivery"]), "state")) {
				add(rawString(t, "runId"))
			}
		}
	}
	s := threadSettlement{tx: tx, thread: thread, runs: runs, changes: changes}
	for _, id := range ids {
		r := recordWithField(runs, "id", id)
		if r == nil {
			continue
		}
		var carried []any
		if id != parent && c.op == "run.interrupt" && input["holdQueue"] != true {
			carried = arrayField(wake, "taskIds")
		}
		before := len(s.changes)
		s.disposeCompletion(r, tasks, carried, ts, "stopped")
		if len(s.changes) == before {
			continue
		}
		delivery := asObject(asObject(r["delegatedCompletion"])["delivery"])
		if delivery == nil || asObject(s.changes[before].payload["delegatedCompletion"])["delivery"] != nil {
			continue
		}
		msg := msgs[rawString(delivery, "messageId")]
		queued := recordWithField(runs, "id", msg["runId"])
		if queued["status"] == "queued" {
			exec, _, err := queuedExecution(tx, c.thread, queued)
			if err != nil {
				return nil, "", err
			}
			s.cancelProjectedRun(queued, nil, exec.node, exec.attempt, nil, false)
		}
	}
	return s.changes, "", nil
}
