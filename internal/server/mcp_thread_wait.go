package server

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"math"
	"slices"
	"time"
)

//go:embed mcp_thread_wait_tool.json
var mcpThreadWaitSchema []byte

const taskCompletionWake = "Completion wakes this thread. Do not wait on it or poll it. Continue other work, and end your turn when none is left."

func waitRunEnded(status string) bool {
	switch status {
	case "completed", "failed", "cancelled", "interrupted", "rolled_back":
		return true
	}
	return false
}

func waitRunOutcome(run object) string {
	status := rawString(run, "status")
	if status == "completed" || status == "cancelled" {
		for _, v := range arrayField(run, "restartCancelledBackgroundWork") {
			task := asObject(v)
			if task["awaited"] == true || task["kind"] != "shell" && task["kind"] != "monitor" {
				return "interrupted"
			}
		}
	}
	return status
}

type threadWaitQuery struct {
	thread, run, caller string
	delegated, output   bool
}

func (s *Server) mcpThreadWait(ctx context.Context, caller mcpCaller, args object) object {
	parent, limits, refusal := s.mcpLinkCaller(ctx, caller, false)
	if refusal != nil {
		return mcpQueueError(refusal)
	}
	id := str(args, "threadId")
	if err := s.ensureLegacyTranscript(id); err != nil {
		return mcpQueueError(err)
	}
	target := parent
	if target == nil || caller.thread != id {
		var err error
		target, err = threadRow(s.exportReaders, id)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return mcpQueueError(err)
		}
	}
	if target == nil || target["deletedAt"] != nil {
		return s.mcpMissingThread(s.exportReaders, id, "Thread "+id+" was not found.", caller.Peer != 1 && (limits.link == nil || limits.link["access"] == "full-access"))
	}
	q := threadWaitQuery{thread: id, run: str(args, "runId"), caller: caller.thread, delegated: args["untilDelegatedWorkSettled"] == true, output: args["untilOutput"] == true}
	timeout, ok := args["timeoutMs"].(float64)
	if !ok {
		timeout = 30000
	}
	result, err := q.wait(ctx, s, time.Duration(max(1, min(45000, timeout)))*time.Millisecond)
	if err != nil {
		return mcpQueueError(err)
	}
	return mcpToolResult(mcpResultJSON(storageContracts.Roots["peer-result:t3_thread_wait"], result))
}

func (q threadWaitQuery) wait(ctx context.Context, s *Server, timeout time.Duration) (object, error) {
	sub := &streamSubscription{topic: "thread/" + q.thread, wake: make(chan struct{}, 1)}
	s.mu.Lock()
	s.subs[sub] = struct{}{}
	s.mu.Unlock()
	defer func() { s.mu.Lock(); delete(s.subs, sub); s.mu.Unlock() }()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	expired := false
	for {
		result, err := q.read(ctx, s)
		if err != nil {
			return nil, err
		}
		if q.run == "" {
			q.run = rawString(result, "runId")
		}
		if result["timedOut"] != true || expired {
			return result, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-s.ctx.Done():
			return nil, s.ctx.Err()
		case <-deadline.C:
			expired = true
		case <-sub.wake:
		}
	}
}

func (q threadWaitQuery) read(ctx context.Context, s *Server) (object, error) {
	tx, err := s.exportReaders.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	thread, err := threadRow(tx, q.thread)
	if errors.Is(err, sql.ErrNoRows) || err == nil && thread["deletedAt"] != nil {
		return nil, &mcpRefusal{"thread_not_found", "Thread " + q.thread + " was not found."}
	}
	if err != nil {
		return nil, err
	}
	runs, err := objects(tx, "SELECT payload_json FROM orchestration_v2_projection_runs WHERE thread_id=? ORDER BY ordinal", q.thread)
	if err != nil {
		return nil, err
	}
	result := object{"threadId": q.thread, "runId": nil, "status": "idle", "timedOut": false}
	var run object
	if q.run != "" {
		i := slices.IndexFunc(runs, func(v object) bool { return v["id"] == q.run })
		if i < 0 {
			return nil, &mcpRefusal{"run_not_found", "Run " + q.run + " does not belong to thread " + q.thread + "."}
		}
		run = runs[i]
	} else if len(runs) > 0 {
		run = runs[len(runs)-1]
	}
	if run == nil {
		return result, nil
	}
	for range runs {
		i := slices.IndexFunc(runs, func(v object) bool { return v["restartContinuationOfRunId"] == run["id"] })
		if i < 0 {
			break
		}
		run = runs[i]
	}
	result["runId"], result["status"] = run["id"], waitRunOutcome(run)
	if out := asObject(run["output"]); out != nil {
		result["output"] = out["value"]
	}
	settled := waitRunEnded(rawString(run, "status"))
	if settled {
		pending, err := pendingRestart(tx, rawString(run, "id"))
		if err != nil {
			return nil, err
		}
		settled = !pending && !(q.output && run["status"] == "completed" && run["outputSchema"] != nil && run["output"] == nil)
	}
	if settled && q.delegated {
		last, err := settledWorkRun(tx, q.thread, runs)
		if err != nil {
			return nil, err
		}
		settled = last != nil
		if settled {
			result["resultRun"] = object{"runId": last["id"], "status": waitRunOutcome(last)}
		}
	}
	result["timedOut"] = !settled
	if !settled && q.caller != "" && result["status"] != "waiting" {
		task := run["delegatedTaskId"]
		if fork := asObject(thread["forkedFrom"]); task == nil && fork["type"] == "node" {
			task = fork["nodeId"]
		}
		if task != nil {
			var wakes bool
			err = tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM orchestration_v2_projection_subagents WHERE subagent_id=? AND thread_id=? AND child_thread_id=?
     AND json_extract(payload_json,'$.origin')='app_owned' AND coalesce(completion_delivery_state,'')!='disposed'
     AND (? OR json_extract(payload_json,'$.result') IS NULL)) AND NOT EXISTS(SELECT 1 FROM orchestration_v2_projection_runtime_requests
     WHERE thread_id=? AND status='pending' AND json_extract(payload_json,'$.responseCapability.type')='live')`, task, q.caller, q.thread, run["delegatedTaskId"] != nil, q.thread).Scan(&wakes)
			if err != nil {
				return nil, err
			}
			if wakes {
				result["next"] = taskCompletionWake
			}
		}
	}
	return result, nil
}

func pendingRestart(tx *sql.Tx, id string) (bool, error) {
	var pending bool
	err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM orchestration_v2_effect_outbox WHERE effect_id=? AND status IN ('pending','running'))", "effect:restart-continuation:"+id).Scan(&pending)
	return pending, err
}

func ranAfter(a, b object) bool {
	end := func(r object) int64 {
		if ts, ok := legacyTime(rawString(r, "completedAt")); ok {
			return ts
		}
		return math.MaxInt64
	}
	if x, y := end(a), end(b); x != y {
		return x > y
	}
	return a["ordinal"].(float64) > b["ordinal"].(float64)
}

func settledWorkRun(tx *sql.Tx, id string, runs []object) (object, error) {
	notices, err := objects(tx, `SELECT json_object('run',run_id,'monitor',json_extract(payload_json,'$.notification.source.kind')='monitor' AND json_extract(payload_json,'$.notification.outcome')='updated',
 'user',json_extract(payload_json,'$.createdBy')='user' AND json_type(payload_json,'$.notification') IS NULL)
 FROM orchestration_v2_projection_messages WHERE thread_id=? AND role='user' AND run_id IS NOT NULL`, id)
	if err != nil {
		return nil, err
	}
	monitor, user := map[string]bool{}, map[string]bool{}
	for _, n := range notices {
		k := rawString(n, "run")
		if n["monitor"] == float64(1) {
			monitor[k] = true
		}
		if n["user"] == float64(1) {
			user[k] = true
		}
	}
	var last object
	allEnded := true
	for _, r := range runs {
		status := rawString(r, "status")
		ended := waitRunEnded(status)
		allEnded = allEnded && ended
		key := rawString(r, "id")
		if monitor[key] || status == "rolled_back" {
			continue
		}
		if !ended {
			if status != "queued" || r["queueHeld"] != true || user[key] {
				return nil, nil
			}
			continue
		}
		if (r["startedAt"] != nil || r["ordinal"] == float64(1)) && (last == nil || ranAfter(r, last)) {
			last = r
		}
	}
	if last == nil {
		if allEnded {
			return runs[len(runs)-1], nil
		}
		return nil, nil
	}
	var busy bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_subagents WHERE thread_id=? AND
 (status IN ('pending','running','waiting') OR (status!='idle' AND completion_delivery_state IN ('pending','claimed'))))
 OR EXISTS(SELECT 1 FROM orchestration_v2_projection_provider_threads p,json_each(p.payload_json,'$.pendingBackgroundTasks') t
 WHERE p.thread_id=? AND (json_extract(t.value,'$.awaited')=1 OR json_extract(t.value,'$.kind') IN ('subagent','background_task')))`, id, id).Scan(&busy)
	if err != nil || busy {
		return nil, err
	}
	pending, err := objects(tx, `SELECT json_object('id',substr(effect_id,length('effect:restart-continuation:')+1)) FROM orchestration_v2_effect_outbox WHERE thread_id=? AND status IN ('pending','running') AND effect_id LIKE 'effect:restart-continuation:%'`, id)
	if err != nil {
		return nil, err
	}
	for _, p := range pending {
		if slices.ContainsFunc(runs, func(r object) bool { return r["id"] == p["id"] && (r["id"] == last["id"] || ranAfter(r, last)) }) {
			return nil, nil
		}
	}
	return last, nil
}
