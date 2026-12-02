package server

import (
	"context"
	"database/sql"
	"slices"
	"time"
)

func (s *Server) readDelegation(ctx context.Context, caller mcpCaller, id string) (object, error) {
	tx, err := s.exportReaders.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	tasks, err := objects(tx, "SELECT payload_json FROM orchestration_v2_projection_subagents WHERE thread_id=? AND subagent_id=? AND origin='app_owned'", caller.thread, id)
	if err != nil {
		return nil, err
	}
	if len(tasks) == 0 {
		return nil, &mcpRefusal{"task_not_found", "No delegated task with id " + id + " exists on thread " + caller.thread + "."}
	}
	task := tasks[0]
	child := rawString(task, "childThreadId")
	thread, err := threadRow(tx, child)
	if err != nil {
		return nil, err
	}
	runs, err := mcpReadRuns(tx, child, -1)
	if err != nil {
		return nil, err
	}
	slices.Reverse(runs)
	transfers, err := objects(tx, `SELECT payload_json FROM orchestration_v2_projection_context_transfers WHERE (source_thread_id=?1 AND target_thread_id=?2 AND type='subagent_spawn') OR (source_thread_id=?2 AND target_thread_id=?1 AND type='subagent_result') ORDER BY rowid`, caller.thread, child)
	if err != nil {
		return nil, err
	}
	terminal, original := transferredResultRun(task, runs, transfers)
	if terminal == nil {
		terminal, err = readyTaskRun(tx, task, original["delegatedTaskId"])
		if err != nil {
			return nil, err
		}
	}
	model := asObject(original["modelSelection"])
	if model == nil {
		model = asObject(task["modelSelection"])
	}
	options := arrayField(model, "options")
	if options == nil {
		options = []any{}
	}
	status := rawString(original, "status")
	if status != "starting" && status != "queued" {
		status = "running"
	}
	r := object{
		"taskId": id, "childThreadId": child, "link": s.mcpThreadLink(caller, child, rawString(thread, "title")),
		"childRunId": original["id"], "childNodeId": id, "status": status, "workState": "working",
		"hasPendingChildRuns": false, "latestTerminalRunId": nil, "latestTerminalStatus": nil,
		"latestTerminalSummary": nil, "latestTerminalResultContextTransferId": nil,
		"providerInstanceId": model["instanceId"], "model": model["model"],
		"executedModel": original["executedModel"], "options": options, "summary": nil,
		"resultContextTransferId": nil, "hasPendingQuestion": false, "pendingApproval": nil,
		"waitTimedOut": false,
	}
	if terminal != nil || task["result"] != nil {
		status = waitRunOutcome(terminal)
		if task["result"] != nil {
			status = rawString(task, "status")
		}
		if status == "rolled_back" {
			status = "cancelled"
		}
		r["status"], r["workState"], r["summary"] = status, "result_available", task["result"]
		if terminal != nil {
			r["latestTerminalRunId"], r["latestTerminalStatus"] = terminal["id"], status
			if r["summary"] == nil {
				report, err := taskReport(tx, terminal, status)
				if err != nil {
					return nil, err
				}
				r["summary"] = report.text
			}
			for _, t := range transfers {
				if t["type"] == "subagent_result" && asObject(t["sourcePoint"])["runId"] == terminal["id"] {
					r["resultContextTransferId"] = t["id"]
					break
				}
			}
		}
	} else {
		if terminalTaskOutcome(original["status"]) {
			r["workState"] = "waiting_for_children"
		}
		r["hasPendingChildRuns"] = slices.ContainsFunc(runs, func(v object) bool { return v["id"] != original["id"] && activeRun(v) && v["queueHeld"] != true })
		pending, err := objects(tx, `SELECT json_object('requestId',q.runtime_request_id,'kind',q.kind,'runId',n.run_id) FROM orchestration_v2_projection_runtime_requests q LEFT JOIN orchestration_v2_projection_nodes n ON n.thread_id=q.thread_id AND n.node_id=q.node_id WHERE q.thread_id=? AND q.status='pending' AND json_extract(q.payload_json,'$.responseCapability.type')='live' ORDER BY q.created_at`, child)
		if err != nil {
			return nil, err
		}
		for _, p := range pending {
			if p["kind"] == "user_input" {
				r["hasPendingQuestion"] = true
			} else if p["runId"] == original["id"] && r["pendingApproval"] == nil {
				r["pendingApproval"] = p
			}
		}
		if r["pendingApproval"] == nil && r["hasPendingQuestion"] == false {
			r["next"] = taskCompletionWake
		}
	}
	return r, tx.Commit()
}

func (s *Server) waitDelegation(ctx context.Context, caller mcpCaller, id, child string, args object) (object, error) {
	sub := &streamSubscription{topic: "thread/" + child, wake: make(chan struct{}, 1)}
	owner := &streamSubscription{topic: "thread/" + caller.thread, wake: sub.wake}
	s.mu.Lock()
	s.subs[sub] = struct{}{}
	s.subs[owner] = struct{}{}
	s.mu.Unlock()
	defer func() { s.mu.Lock(); delete(s.subs, sub); delete(s.subs, owner); s.mu.Unlock() }()
	ms, ok := args["timeoutMs"].(float64)
	if !ok {
		ms = 30000
	}
	timer := time.NewTimer(time.Duration(max(1, min(ms, 45000))) * time.Millisecond)
	defer timer.Stop()
	for {
		r, err := s.readDelegation(ctx, caller, id)
		if err != nil {
			return nil, err
		}
		if r["next"] == nil {
			if !terminalTaskOutcome(r["status"]) {
				if _, err = s.changeDelegationPolicy(caller, id, false, args); err != nil {
					return nil, err
				}
			}
			return r, nil
		}
		select {
		case <-sub.wake:
			continue
		case <-s.ctx.Done():
			return nil, s.ctx.Err()
		case <-ctx.Done():
			_, err = s.changeDelegationPolicy(caller, id, false, args)
			if err != nil {
				return nil, err
			}
			return nil, ctx.Err()
		case <-timer.C:
			_, err = s.changeDelegationPolicy(caller, id, false, args)
			if err != nil {
				return nil, err
			}
			r["waitTimedOut"] = true
			return r, nil
		}
	}
}

func (s *Server) changeDelegationPolicy(caller mcpCaller, id string, dispose bool, args object) (object, error) {
	op, key := "delegated_task.wake-policy", "delegate-task-wake-policy"
	if dispose {
		op, key = "delegated_task.completion-delivery.dispose", "cancel-task-completion-delivery"
	}
	c := sidebarCommand{thread: caller.thread, id: "command" + mcpCommandSuffix(caller, key, args), op: op}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if previous, err := c.replay(tx); previous != nil || err != nil {
		return previous, err
	}
	parent, err := threadRow(tx, caller.thread)
	if err != nil {
		return nil, err
	}
	rows, err := objects(tx, "SELECT payload_json FROM orchestration_v2_projection_subagents WHERE thread_id=? AND subagent_id=? AND origin='app_owned'", caller.thread, id)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	t := rows[0]
	d := threadSettlement{tx: tx, thread: parent}
	ts := now()
	if dispose {
		if err = d.resolveTaskDelivery(t, nil, true, ts); err != nil {
			return nil, err
		}
	} else if t["completionWake"] != "always" {
		t["completionWake"] = "always"
		d.add("subagent.updated", ts, t, changeMeta(t["runId"], id, t["providerInstanceId"], t["driver"]))
	}
	seq, err := threadSequence(tx, caller.thread)
	if err != nil {
		return nil, err
	}
	r, err := c.commitChanges(tx, d.changes, ts, seq)
	if err == nil {
		s.signalStream("thread/"+caller.thread, false)
		s.requestTaskWakes()
	}
	return r, err
}

func (s *Server) cancelDelegation(ctx context.Context, caller mcpCaller, limits queueCaller, id string, args, result object) object {
	child := rawString(result, "childThreadId")
	rows, err := objects(s.exportReaders, `WITH RECURSIVE tree(id) AS (SELECT ? UNION SELECT child_thread_id FROM orchestration_v2_projection_subagents s JOIN tree ON s.thread_id=tree.id WHERE s.origin='app_owned' AND s.child_thread_id IS NOT NULL) SELECT payload_json FROM orchestration_v2_projection_threads JOIN tree ON thread_id=tree.id WHERE deleted_at IS NULL`, child)
	if err != nil {
		return mcpQueueError(err)
	}
	for _, r := range rows {
		if _, _, deny := launchMcpModes(limits, r); deny != nil {
			return deny
		}
	}
	reason := "Stopped by an agent"
	if r := rawString(args, "reason"); r != "" {
		reason += ": " + r
	}
	stopped := s.mcpStopThread(ctx, child, "command"+mcpCommandSuffix(caller, "cancel-task", args), reason, limits)
	if stopped["isError"] == true {
		return stopped
	}
	if _, err = s.changeDelegationPolicy(caller, id, true, args); err != nil {
		return mcpQueueError(err)
	}
	status := result["status"]
	if !terminalTaskOutcome(status) {
		status = "cancel_requested"
	}
	return delegationResult("task_cancel", object{"taskId": id, "status": status})
}
