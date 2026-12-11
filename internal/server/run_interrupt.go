package server

import (
	"cmp"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

type runControl struct {
	native                                  *nativeStop
	live, target                            string
	cancelStart                             bool
	settled                                 []threadChange
	effect, checkpoint, stopTasks, subagent object
}

func interruptibleStart(run object) bool {
	return run["status"] == "preparing" || run["status"] == "starting" || run["status"] == "running"
}

func (c sidebarCommand) interruptChanges(tx *sql.Tx, run, input object, ts string, background bool, work interruptWork) ([]threadChange, string, error) {
	msg := fmt.Sprintf("Run %s is not interruptible.", rawString(input, "runId"))
	if run == nil {
		return nil, msg, nil
	}
	exec, pt, err := queuedExecution(tx, c.thread, run)
	if err != nil {
		return nil, "", err
	}
	if exec.node == nil || pt == nil {
		return nil, msg, nil
	}
	turns, err := storedObjects(tx, "OrchestrationV2ProviderTurnJson", `SELECT payload_json FROM orchestration_v2_projection_provider_turns WHERE thread_id=? AND run_attempt_id=? AND (? OR status='running') ORDER BY provider_thread_id DESC,ordinal DESC LIMIT 1`, c.thread, run["activeAttemptId"], run["status"] == "running" || background)
	if err != nil {
		return nil, "", err
	}
	if background && len(turns) == 0 {
		turns, err = storedObjects(tx, "OrchestrationV2ProviderTurnJson", "SELECT payload_json FROM orchestration_v2_projection_provider_turns WHERE thread_id=? AND provider_thread_id=? ORDER BY ordinal DESC LIMIT 1", c.thread, pt["id"])
		if err != nil {
			return nil, "", err
		}
	}
	id := rawString(run, "id")
	if len(turns) == 0 {
		if !interruptibleStart(run) {
			return nil, msg, nil
		}
		if exec.attempt == nil {
			return nil, "Run " + id + " has no active attempt to interrupt.", nil
		}
		rows, err := storedObjects(tx, "OrchestrationV2TurnItemJson", `SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND run_id=? AND type='command_execution' AND status='running' AND json_extract(payload_json,'$.input')='Preparing workspace' ORDER BY ordinal LIMIT 1`, c.thread, id)
		if err != nil {
			return nil, "", err
		}
		c.control.target, c.control.cancelStart = id, true
		if scope := exec.node["checkpointScopeId"]; scope != nil {
			c.control.checkpoint = object{"runId": id, "scopeId": scope}
		}
		request := c.stopMarker(run, input, ts, nil)
		result := interruptResult(request, nil, "Run interrupted before provider start")
		changes := []threadChange{request, result}
		for _, item := range rows {
			item["status"], item["completedAt"], item["updatedAt"], item["title"] = "interrupted", ts, ts, "Workspace preparation interrupted"
			item["output"] = input["reason"]
			if item["output"] == nil {
				item["output"] = "Interrupted before provider start"
			}
			changes = append(changes, threadChange{"turn-item.updated", ts, item, request.meta, nil})
		}
		for _, part := range []struct {
			kind    string
			payload object
		}{{"run-attempt.updated", exec.attempt}, {"node.updated", exec.node}, {"run.updated", run}} {
			part.payload["status"], part.payload["completedAt"] = "interrupted", ts
			changes = append(changes, threadChange{part.kind, ts, part.payload, request.meta, nil})
		}
		return changes, "", nil
	}
	turn := turns[0]
	request := c.stopMarker(run, input, ts, turn["id"])
	if c.control.live == id && pt["providerSessionId"] != nil {
		c.control.target, c.control.effect = id, request.payload
		return []threadChange{request}, "", nil
	}
	settled, err := c.interruptDetached(tx, run, exec, pt, turn, request, ts)
	if err != nil {
		return nil, "", err
	}
	// The request precedes queue holds; detached turn settlement follows them.
	n := newNativeStop(tx, c.thread, ts, settled)
	if err := work.settle(run, pt, n); err != nil {
		return nil, "", err
	}
	c.control.native = n
	c.control.settled = append(settled, n.changes...)
	return []threadChange{request}, "", nil
}

type interruptWork struct {
	*shellWork
	runs         []object
	liveProvider string
}

func (w interruptWork) settle(target, stopped object, n *nativeStop) error {
	ts := n.at
	var parent *nativeProjection
	through := queueNumber(target, "ordinal")
	survives := func(p any) bool {
		return w.liveProvider != "" && p == w.liveProvider && p != stopped["id"]
	}
	slices.SortFunc(w.items, func(a, b object) int {
		return cmp.Or(cmp.Compare(queueNumber(a, "ordinal"), queueNumber(b, "ordinal")), strings.Compare(rawString(a, "id"), rawString(b, "id")))
	})
	byID := indexRecords(w.runs, "id")
	for _, item := range w.items {
		r := byID[rawString(item, "runId")]
		if shellItemTask(item) == nil || survives(item["providerThreadId"]) || queueNumber(r, "ordinal") > through {
			continue
		}
		delete(item, "owningProviderInstanceId")
		n.end("turn-item.updated", n.parent, item, changeMeta(item["runId"], item["nodeId"], r["providerInstanceId"], nil))
		if item["type"] == "subagent" {
			if parent == nil {
				var err error
				parent, err = n.projection(n.parent, false)
				if err != nil {
					return err
				}
			}
			if err := n.endTrees(parent, []object{item}); err != nil {
				return err
			}
		}
	}
	slices.SortFunc(w.providers, func(a, b object) int {
		return cmp.Or(cmp.Compare(queueNumber(a, "firstRunOrdinal"), queueNumber(b, "firstRunOrdinal")), strings.Compare(rawString(a, "id"), rawString(b, "id")))
	})
	for _, p := range w.providers {
		if survives(p["id"]) || len(arrayField(p, "pendingBackgroundTasks")) == 0 {
			continue
		}
		if p["status"] == "active" && p["lastRunOrdinal"] != nil && queueNumber(p, "lastRunOrdinal") <= through {
			p["status"] = "idle"
		}
		p["pendingBackgroundTasks"], p["updatedAt"] = []any{}, ts
		n.changes = append(n.changes, threadChange{"provider-thread.updated", ts, p, changeMeta(nil, nil, p["providerInstanceId"], p["driver"]), nil})
	}
	return nil
}

func interruptResult(request threadChange, providerTurn, reason any) threadChange {
	item := maps.Clone(request.payload)
	item["parentItemId"] = item["id"]
	item["id"] = strings.TrimSuffix(rawString(item, "id"), "request") + "result"
	item["type"], item["status"], item["title"], item["providerTurnId"], item["message"] = "run_interrupt_result", "interrupted", "Interrupted", providerTurn, reason
	return threadChange{"turn-item.updated", request.at, item, request.meta, nil}
}

func (c sidebarCommand) saveRunControl(tx *sql.Tx, ts string) error {
	if req := c.control.subagent; req != nil {
		id := "effect:" + c.id + ":subagent.stop:" + rawString(asObject(req["subagent"]), "id")
		_, err := tx.Exec(`INSERT INTO orchestration_v2_effect_outbox(effect_id,command_id,thread_id,effect_type,payload_json,status,attempt_count,available_at,created_at,updated_at) VALUES(?,?,?,'provider-turn.interrupt',?,'pending',0,?,?,?)`, id, c.id, c.thread, jsonValue(req), ts, ts, ts)
		return err
	}
	if c.control.effect != nil {
		if err := c.enqueueInterrupt(tx, c.control.effect, ts); err != nil {
			return err
		}
	}
	if cap := c.control.checkpoint; cap != nil {
		err := enqueueCheckpoint(tx, c.thread, cap["runId"], cap["scopeId"], ts)
		if err != nil {
			return err
		}
	}
	if request := c.control.stopTasks; request != nil {
		id := "effect:" + c.id + ":delegated-tasks.stop"
		_, err := tx.Exec(`INSERT INTO orchestration_v2_effect_outbox(effect_id,command_id,thread_id,effect_type,payload_json,status,attempt_count,available_at,created_at,updated_at) VALUES(?,?,?,'delegated-tasks.stop',?,'pending',0,?,?,?)`, id, c.id, c.thread, jsonValue(request), ts, ts, ts)
		return err
	}
	return nil
}

func (c sidebarCommand) interruptDetached(tx *sql.Tx, run object, exec *preparedRun, pt, turn object, request threadChange, ts string) ([]threadChange, error) {
	var changes []threadChange
	if exec.attempt == nil || run["status"] != "running" || exec.attempt["status"] == "pending" {
		return changes, nil
	}
	finish := func(kind string, p object, node any) {
		p["status"], p["completedAt"] = "interrupted", ts
		changes = append(changes, threadChange{kind, ts, p, changeMeta(run["id"], node, run["providerInstanceId"], nil), nil})
	}
	if turn["status"] == "running" {
		finish("provider-turn.updated", turn, exec.node["id"])
	}
	if exec.attempt["status"] == "running" {
		finish("run-attempt.updated", exec.attempt, exec.node["id"])
	}
	if pt["status"] == "active" && pt["lastRunOrdinal"] == run["ordinal"] {
		pt["status"], pt["updatedAt"] = "idle", ts
		changes = append(changes, threadChange{"provider-thread.updated", ts, pt, request.meta, nil})
	}
	msgs, err := storedObjects(tx, "OrchestrationV2ConversationMessageJson", "SELECT payload_json FROM orchestration_v2_projection_messages WHERE thread_id=? AND run_id=? AND streaming=1 ORDER BY created_at,message_id", c.thread, run["id"])
	if err != nil {
		return nil, err
	}
	for _, m := range msgs {
		m["streaming"], m["updatedAt"] = false, ts
		node := m["nodeId"]
		if node == nil {
			node = run["rootNodeId"]
		}
		changes = append(changes, threadChange{"message.updated", ts, m, changeMeta(run["id"], node, run["providerInstanceId"], nil), nil})
	}
	more, err := c.interruptOwnedWork(tx, run, ts)
	if err != nil {
		return nil, err
	}
	changes = append(changes, more...)
	changes = append(changes, interruptResult(request, exec.node["providerTurnId"], request.payload["message"]))
	run = maps.Clone(run)
	delete(run, "delegatedCompletion")
	finish("run.updated", run, exec.node["id"])
	if scope := exec.node["checkpointScopeId"]; scope != nil {
		c.control.checkpoint = object{"type": "checkpoint.capture", "runId": run["id"], "scopeId": scope}
	}
	return changes, nil
}

func (c sidebarCommand) interruptOwnedWork(tx *sql.Tx, run object, ts string) ([]threadChange, error) {
	nodes, err := storedObjects(tx, "OrchestrationV2ExecutionNodeJson", `SELECT payload_json FROM orchestration_v2_projection_nodes WHERE thread_id=? AND run_id=? AND status IN ('pending','running','waiting') AND node_id NOT IN (SELECT subagent_id FROM orchestration_v2_projection_subagents WHERE origin='app_owned' AND run_id=orchestration_v2_projection_nodes.run_id) ORDER BY coalesce(started_at,''),node_id`, c.thread, run["id"])
	if err != nil {
		return nil, err
	}
	tasks, err := storedObjects(tx, "OrchestrationV2SubagentJson", "SELECT payload_json FROM orchestration_v2_projection_subagents WHERE thread_id=? AND run_id=? AND origin='provider_native' ORDER BY coalesce(started_at,''),subagent_id", c.thread, run["id"])
	if err != nil {
		return nil, err
	}
	n := newNativeStop(tx, c.thread, ts, nil)
	// Run settlement visits each subagent with its node, then all remaining open nodes.
	byID := indexRecords(nodes, "id")
	for _, task := range tasks {
		id := rawString(task, "id")
		n.end("subagent.updated", c.thread, task, changeMeta(run["id"], id, task["providerInstanceId"], task["driver"]))
		n.end("node.updated", c.thread, byID[id], changeMeta(run["id"], id, run["providerInstanceId"], nil))
	}
	for _, node := range nodes {
		n.end("node.updated", c.thread, node, changeMeta(run["id"], node["id"], run["providerInstanceId"], nil))
	}
	changes := n.changes
	for _, part := range []struct{ kind, schema, query, node string }{
		{"turn-item.updated", "OrchestrationV2TurnItemJson", `SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND run_id=? AND ((type IN ('assistant_message','reasoning') AND status IN ('pending','running','waiting')) OR (type IN ('approval_request','user_input_request') AND status='waiting')) ORDER BY type IN ('approval_request','user_input_request'),ordinal,turn_item_id`, "nodeId"},
		{"runtime-request.updated", "OrchestrationV2RuntimeRequestJson", `SELECT q.payload_json FROM orchestration_v2_projection_runtime_requests q JOIN orchestration_v2_projection_nodes n ON n.node_id=q.node_id WHERE q.thread_id=? AND n.run_id=? AND q.status='pending' ORDER BY q.created_at,q.runtime_request_id`, "nodeId"},
	} {
		rows, err := storedObjects(tx, part.schema, part.query, c.thread, run["id"])
		if err != nil {
			return nil, err
		}
		for _, p := range rows {
			switch part.kind {
			case "runtime-request.updated":
				p["status"], p["resolvedAt"], p["responseCapability"] = "cancelled", ts, object{"type": "not_resumable", "reason": "The run was interrupted."}
			case "turn-item.updated":
				p["updatedAt"] = ts
				if _, ok := p["streaming"]; ok {
					p["streaming"] = false
				}
				fallthrough
			default:
				p["status"], p["completedAt"] = "interrupted", ts
			}
			changes = append(changes, threadChange{part.kind, ts, p, changeMeta(run["id"], p[part.node], run["providerInstanceId"], nil), nil})
		}
	}
	return changes, nil
}

var errDeletedTurn = errors.New("turn belongs to a deleted thread")

// Read under the writer transaction so a late callback cannot undo a committed stop or deletion.
func (t *turn) checkStart(tx *sql.Tx) error {
	return checkTurnStart(tx, t.thread["id"], t.id, t.run["activeAttemptId"])
}

func checkTurnStart(tx *sql.Tx, thread, run, attempt any) error {
	var deleted, stopped bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_threads WHERE thread_id=? AND deleted_at IS NOT NULL),
	EXISTS(SELECT 1 FROM orchestration_v2_projection_runs WHERE run_id=? AND (status='interrupted' OR json_extract(payload_json,'$.activeAttemptId') IS NOT ?))`,
		thread, run, attempt).Scan(&deleted, &stopped)
	if err != nil {
		return err
	}
	if deleted {
		return errDeletedTurn
	}
	if stopped {
		return errTurnInterrupted
	}
	return nil
}

// The provider may acknowledge Stop after the command that requested it has returned.
func (c sidebarCommand) settleStoppedTurn(tx *sql.Tx, turnID, ts, reason string) ([]threadChange, error) {
	turns, err := storedObjects(tx, "OrchestrationV2ProviderTurnJson", "SELECT payload_json FROM orchestration_v2_projection_provider_turns WHERE thread_id=? AND provider_turn_id=?", c.thread, turnID)
	if err != nil || len(turns) == 0 {
		return nil, err
	}
	turn := turns[0]
	var runID string
	err = tx.QueryRow("SELECT run_id FROM orchestration_v2_projection_run_attempts WHERE thread_id=? AND attempt_id=?", c.thread, turn["runAttemptId"]).Scan(&runID)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	runs, err := storedObjects(tx, "OrchestrationV2RunJson", "SELECT payload_json FROM orchestration_v2_projection_runs WHERE thread_id=? ORDER BY ordinal", c.thread)
	if err != nil {
		return nil, err
	}
	run := recordWithField(runs, "id", runID)
	if run == nil || interruptibleStart(run) && run["activeAttemptId"] != turn["runAttemptId"] {
		return nil, nil
	}
	providers, err := loadShellWork(tx, []object{{"id": c.thread}})
	if err != nil {
		return nil, err
	}
	w := interruptWork{shellWork: providers[c.thread], runs: runs}
	stopped := recordWithField(w.providers, "id", turn["providerThreadId"])
	var changes []threadChange
	if run["status"] == "running" && run["activeAttemptId"] == turn["runAttemptId"] {
		exec, _, err := queuedExecution(tx, c.thread, run)
		if err != nil {
			return nil, err
		}
		if exec.node != nil {
			markers, err := storedObjects(tx, "OrchestrationV2TurnItemJson", "SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND run_id=? AND type='run_interrupt_request' ORDER BY ordinal DESC LIMIT 1", c.thread, runID)
			if err != nil {
				return nil, err
			}
			request := c.stopMarker(run, nil, ts, turnID)
			if len(markers) > 0 {
				request.payload = markers[0]
			}
			if reason != "" {
				request.payload["message"] = reason
			}
			changes, err = c.interruptDetached(tx, run, exec, stopped, turn, request, ts)
			if err != nil {
				return nil, err
			}
		}
	}
	for _, other := range runs {
		if other["id"] != runID && interruptibleStart(other) {
			return changes, nil
		}
	}
	n := newNativeStop(tx, c.thread, ts, changes)
	if err = w.settle(run, stopped, n); err != nil {
		return nil, err
	}
	c.control.native = n
	return append(changes, n.changes...), nil
}
