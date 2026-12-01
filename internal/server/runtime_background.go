package server

import (
	"cmp"
	"database/sql"
)

// All rows belong to the recovery transaction's original snapshot. Late notes update a
// single field so that recording lost work preserves the run's new lifecycle state.
func recoverBackgroundWork(tx *sql.Tx, thread, ts string, prior []threadChange, lost, buffered []object) ([]threadChange, error) {
	n := newNativeStop(tx, thread, ts, prior)
	n.status = "cancelled"
	p := &nativeProjection{thread: thread}
	var runs, providers, sessions []object
	for _, read := range []struct {
		dest          *[]object
		schema, query string
	}{
		{&runs, "OrchestrationV2RunJson", recoveryRuns},
		{&p.tasks, "OrchestrationV2SubagentJson", recoverySubagents},
		{&p.nodes, "OrchestrationV2ExecutionNodeJson", recoveryNodes},
		{&p.items, "OrchestrationV2TurnItemJson", recoveryTurnItems},
		{&p.turns, "OrchestrationV2ProviderTurnJson", recoveryProviderTurns},
		{&providers, "OrchestrationV2ProviderThreadJson", recoveryProviderThreads},
		{&sessions, "OrchestrationV2ProviderSessionJson", recoveryProviderSessions},
	} {
		rows, err := storedObjects(tx, read.schema, read.query, thread)
		if err != nil {
			return nil, err
		}
		*read.dest = rows
	}
	p.index()
	t, err := threadRow(tx, thread)
	if err != nil {
		return nil, err
	}
	cut := map[string]bool{}
	for _, batch := range [][]object{lost, buffered} {
		for _, r := range batch {
			cut[rawString(r, "id")] = true
		}
	}
	work := restartWork{entries: map[string][]object{}, nativeIDs: map[string]bool{}}
	byRun := groupRecords(p.items, "runId")
	owners := indexRecords(providers, "id")
	runsByID := indexRecords(runs, "id")
	for _, r := range runs {
		if !cut[rawString(r, "id")] {
			continue
		}
		for _, it := range byRun[rawString(r, "id")] {
			if !boundDelegation(it) && (r["status"] == "waiting" || it["type"] == "subagent" && it["origin"] == "provider_native") {
				work.recordItem(it, r, owners)
			}
		}
	}
	for _, task := range p.tasks {
		if task["origin"] == "app_owned" && cut[rawString(task, "runId")] && task["completionWake"] == "settled_only" && openWork(task) {
			task["completionWake"], task["updatedAt"] = "always", ts
			n.changes = append(n.changes, threadChange{"subagent.updated", ts, task, changeMeta(task["runId"], task["id"], task["providerInstanceId"], task["driver"]), nil})
		}
	}
	fallback := rawString(t, "providerInstanceId")
	if len(providers) > 0 {
		fallback = cmp.Or(rawString(providers[0], "providerInstanceId"), fallback)
	}
	for _, it := range p.items {
		if cut[rawString(it, "runId")] || boundDelegation(it) || (it["type"] != "command_execution" && it["type"] != "dynamic_tool" && it["type"] != "subagent") {
			continue
		}
		r := runsByID[rawString(it, "runId")]
		work.recordItem(it, r, owners)
		owner := cmp.Or(rawString(r, "providerInstanceId"), rawString(it, "providerInstanceId"), rawString(owners[rawString(it, "providerThreadId")], "providerInstanceId"), fallback)
		meta := changeMeta(it["runId"], it["nodeId"], owner, nil)
		n.end("turn-item.updated", thread, it, meta)
		n.end("node.updated", thread, p.nodesByID[rawString(it, "nodeId")], meta)
	}
	for _, task := range p.tasks {
		if task["origin"] == "provider_native" {
			n.endAgent(p, rawString(task, "id"))
		}
	}
	n.endChildRoots(p, t["providerInstanceId"])
	for _, pt := range providers {
		if pt["status"] != "active" && len(arrayField(pt, "pendingBackgroundTasks")) == 0 {
			continue
		}
		work.recordRoster(pt)
		if pt["status"] == "active" {
			pt["status"] = "idle"
		}
		pt["pendingBackgroundTasks"], pt["updatedAt"] = []any{}, ts
		n.changes = append(n.changes, threadChange{"provider-thread.updated", ts, pt, changeMeta(nil, nil, pt["providerInstanceId"], pt["driver"]), nil})
	}
	for _, sess := range sessions {
		if sess["status"] == "stopped" || sess["status"] == "error" && len(arrayField(sess, "extensionStatuses")) == 0 {
			continue
		}
		if sess["status"] != "error" {
			sess["status"], sess["lastError"] = "stopped", nil
		}
		if _, ok := sess["extensionStatuses"]; ok {
			sess["extensionStatuses"] = []any{}
		}
		sess["updatedAt"] = ts
		n.changes = append(n.changes, threadChange{"provider-session.updated", ts, sess, changeMeta(nil, nil, sess["providerInstanceId"], sess["driver"]), nil})
	}
	return append(append(prior, n.changes...), work.changes(runs, ts)...), nil
}

func boundDelegation(it object) bool {
	return it["type"] == "subagent" && it["origin"] == "app_owned" && (it["childThreadId"] != nil || it["remoteChild"] != nil)
}
