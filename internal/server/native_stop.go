package server

import (
	"database/sql"
	"maps"
)

type nativeEventKey struct{ kind, id string }

type nativeStop struct {
	tx                 *sql.Tx
	parent, at, status string
	written            map[nativeEventKey]string
	visited            map[string]bool
	changes            []threadChange
}

func newNativeStop(tx *sql.Tx, parent, ts string, prior []threadChange) *nativeStop {
	n := &nativeStop{tx: tx, parent: parent, at: ts, status: "interrupted", written: map[nativeEventKey]string{}, visited: map[string]bool{}}
	for _, v := range prior {
		n.written[nativeEventKey{v.kind, rawString(v.payload, "id")}] = parent
	}
	return n
}

func openWork(row object) bool {
	return row["status"] == "pending" || row["status"] == "running" || row["status"] == "waiting"
}

func (n *nativeStop) end(kind, thread string, row, meta object) {
	key := nativeEventKey{kind, rawString(row, "id")}
	if !openWork(row) || n.written[key] != "" {
		return
	}
	p := maps.Clone(row)
	p["status"], p["completedAt"] = n.status, n.at
	if kind == "turn-item.updated" || kind == "subagent.updated" {
		p["updatedAt"] = n.at
	}
	if kind == "turn-item.updated" && (p["type"] == "reasoning" || p["type"] == "assistant_message") {
		p["streaming"] = false
	}
	n.written[key] = thread
	n.changes = append(n.changes, threadChange{kind, n.at, p, meta, nil})
}

type nativeProjection struct {
	thread                            string
	tasks, nodes, items, turns        []object
	tasksByID, nodesByID, cardsByTask map[string]object
	itemsByNode, turnsByNode          map[string][]object
}

func indexRecords(rows []object, field string) map[string]object {
	byKey := make(map[string]object, len(rows))
	for _, row := range rows {
		key := rawString(row, field)
		if key != "" && byKey[key] == nil {
			byKey[key] = row
		}
	}
	return byKey
}

func groupRecords(rows []object, field string) map[string][]object {
	byKey := make(map[string][]object)
	for _, row := range rows {
		key := rawString(row, field)
		byKey[key] = append(byKey[key], row)
	}
	return byKey
}

func (p *nativeProjection) index() {
	p.tasksByID = indexRecords(p.tasks, "id")
	p.nodesByID = indexRecords(p.nodes, "id")
	p.cardsByTask = indexRecords(p.items, "subagentId")
	p.itemsByNode = groupRecords(p.items, "nodeId")
	p.turnsByNode = groupRecords(p.turns, "nodeId")
}

func (n *nativeStop) projection(thread string, child bool) (*nativeProjection, error) {
	p := &nativeProjection{thread: thread}
	scope := ""
	if child {
		scope = " AND run_id IS NULL"
	}
	for _, f := range []struct {
		dest          *[]object
		schema, query string
	}{
		{&p.tasks, "OrchestrationV2SubagentJson", "SELECT payload_json FROM orchestration_v2_projection_subagents WHERE thread_id=? AND origin='provider_native' ORDER BY coalesce(started_at,''),subagent_id"},
		{&p.nodes, "OrchestrationV2ExecutionNodeJson", "SELECT payload_json FROM orchestration_v2_projection_nodes WHERE thread_id=? AND status IN ('pending','running','waiting') ORDER BY coalesce(started_at,''),node_id"},
		{&p.items, "OrchestrationV2TurnItemJson", "SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND status IN ('pending','running','waiting')" + scope + " ORDER BY ordinal,turn_item_id"},
	} {
		rows, err := storedObjects(n.tx, f.schema, f.query, thread)
		if err != nil {
			return nil, err
		}
		*f.dest = rows
	}
	if child {
		var err error
		p.turns, err = storedObjects(n.tx, "OrchestrationV2ProviderTurnJson", "SELECT payload_json FROM orchestration_v2_projection_provider_turns WHERE thread_id=? AND run_attempt_id IS NULL AND status IN ('pending','running','waiting') ORDER BY provider_thread_id,ordinal", thread)
		if err != nil {
			return nil, err
		}
	}
	p.index()
	return p, nil
}

func (n *nativeStop) endAgent(p *nativeProjection, id string) {
	task := p.tasksByID[id]
	if task == nil {
		return
	}
	meta := changeMeta(task["runId"], id, task["providerInstanceId"], nil)
	n.end("subagent.updated", p.thread, task, changeMeta(task["runId"], id, task["providerInstanceId"], task["driver"]))
	n.end("node.updated", p.thread, p.nodesByID[id], meta)
	n.end("turn-item.updated", p.thread, p.cardsByTask[id], meta)
}

func (n *nativeStop) endChildRoots(p *nativeProjection, provider any) {
	for _, node := range p.nodes {
		if node["kind"] != "root_turn" || node["runId"] != nil {
			continue
		}
		meta := changeMeta(nil, node["id"], provider, nil)
		n.end("node.updated", p.thread, node, meta)
		for _, item := range p.itemsByNode[rawString(node, "id")] {
			if item["runId"] == nil {
				n.end("turn-item.updated", p.thread, item, meta)
			}
		}
		for _, turn := range p.turnsByNode[rawString(node, "id")] {
			if turn["runAttemptId"] == nil {
				n.end("provider-turn.updated", p.thread, turn, meta)
			}
		}
	}
}

type dyingAgent struct {
	projection *nativeProjection
	ref        object
}

// Follow native ownership even when the intermediary task has already ended.
// A child thread can contain user-owned runs alongside the provider's runless work.
func (n *nativeStop) endTrees(parent *nativeProjection, refs []object) error {
	queue := make([]dyingAgent, 0, len(refs))
	for _, ref := range refs {
		queue = append(queue, dyingAgent{parent, ref})
	}
	for len(queue) > 0 {
		entry := queue[0]
		queue = queue[1:]
		ref := entry.ref
		id := rawString(ref, "subagentId")
		if id == "" {
			id = rawString(ref, "id")
		}
		n.endAgent(entry.projection, id)
		child := rawString(ref, "childThreadId")
		if ref["origin"] != "provider_native" || child == "" || n.visited[child] {
			continue
		}
		n.visited[child] = true
		var present bool
		if err := n.tx.QueryRow("SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_threads WHERE thread_id=?)", child).Scan(&present); err != nil {
			return err
		}
		if !present {
			continue
		}
		p, err := n.projection(child, true)
		if err != nil {
			return err
		}
		n.endChildRoots(p, ref["providerInstanceId"])
		for _, it := range p.items {
			if it["type"] == "subagent" {
				queue = append(queue, dyingAgent{p, it})
			}
		}
		for _, task := range p.tasks {
			if task["runId"] == nil {
				queue = append(queue, dyingAgent{p, task})
			}
		}
	}
	return nil
}

func (c sidebarCommand) staleNative(tx *sql.Tx, ts string) ([]threadChange, error) {
	rows, err := storedObjects(tx, "OrchestrationV2SubagentJson", `SELECT a.payload_json FROM orchestration_v2_projection_subagents a WHERE a.thread_id=? AND a.origin='provider_native' AND a.run_id IS NOT NULL AND a.status IN ('pending','running','waiting') AND NOT EXISTS (SELECT 1 FROM orchestration_v2_projection_turn_items i WHERE i.thread_id=a.thread_id AND i.type='subagent' AND i.status IN ('pending','running','waiting') AND json_extract(i.payload_json,'$.subagentId')=a.subagent_id) ORDER BY coalesce(a.started_at,''),a.subagent_id`, c.thread)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	n := newNativeStop(tx, c.thread, ts, nil)
	p, err := n.projection(c.thread, false)
	if err != nil {
		return nil, err
	}
	if err = n.endTrees(p, rows); err != nil {
		return nil, err
	}
	c.control.native = n
	return n.changes, nil
}

func (c *runControl) notifyChildren(s *Server) {
	if c == nil || c.native == nil {
		return
	}
	for child := range c.native.visited {
		if child != c.native.parent {
			s.signalStream("thread/"+child, false)
		}
	}
}
