package server

import (
	"database/sql"
	"errors"
)

// These are the control records a bounded snapshot needs even if their turn has
// scrolled off screen. Keep the selection in SQLite, before schema decoding.
const liveRunSQL = "('queued','preparing','starting','running','waiting')"
const liveNodeSQL = "('pending','starting','running','waiting')"
const liveProviderSQL = "('starting','running','waiting')"
const todoOwnerSQL = `WITH latest AS (
 SELECT p.plan_id,p.run_id,r.provider_thread_id FROM orchestration_v2_projection_plans p
 JOIN orchestration_v2_projection_runs r ON r.run_id=p.run_id AND r.thread_id=p.thread_id
 WHERE p.thread_id=? AND p.kind='todo_list' AND p.status<>'superseded'
 ORDER BY r.ordinal DESC,p.plan_id DESC LIMIT 1)
 SELECT coalesce((SELECT p.plan_id FROM orchestration_v2_projection_turn_items i
 JOIN orchestration_v2_projection_plans p ON p.plan_id=json_extract(i.payload_json,'$.planId')
 WHERE i.thread_id=?1 AND i.run_id=latest.run_id AND i.type='todo_list' AND p.thread_id=?1
 AND p.run_id=latest.run_id AND p.kind='todo_list' AND p.status<>'superseded'
 ORDER BY i.ordinal DESC LIMIT 1),plan_id),run_id,provider_thread_id,
 (SELECT max(plan_id) FROM orchestration_v2_projection_plans WHERE thread_id=?1 AND run_id=latest.run_id) FROM latest`

const latestShellRunSQL = `WITH runs AS MATERIALIZED (
 SELECT r.*, (r.status<>'failed' AND EXISTS(SELECT 1 FROM orchestration_v2_projection_messages m
 WHERE m.message_id=json_extract(r.payload_json,'$.userMessageId') AND m.role='user'
 AND lower(trim(json_extract(m.payload_json,'$.text'),char(9,10,11,12,13,32,160,5760,8192,8193,8194,8195,8196,8197,8198,8199,8200,8201,8202,8232,8233,8239,8287,12288,65279)))='/compact'
 AND coalesce(json_array_length(m.payload_json,'$.attachments'),0)=0 AND (json_extract(m.payload_json,'$.idleCompaction') IS NOT NULL
 OR (json_extract(m.payload_json,'$.createdBy')='agent' AND json_extract(m.payload_json,'$.creationSource')='server')))
 AND NOT EXISTS(SELECT 1 FROM orchestration_v2_projection_turn_items i WHERE i.thread_id=r.thread_id
 AND i.run_id=r.run_id AND i.type='compaction' AND i.status='failed')) silent
 FROM orchestration_v2_projection_runs r WHERE r.thread_id=?)
 SELECT run_id FROM runs r WHERE NOT silent
 AND NOT (status='queued' AND json_extract(payload_json,'$.queueHeld') IS 1)
 AND NOT (status='cancelled' AND json_extract(payload_json,'$.startedAt') IS NULL AND completed_at IS NOT NULL
 AND EXISTS(SELECT 1 FROM runs e WHERE e.ordinal<r.ordinal AND e.status<>'queued' AND NOT e.silent
 AND (e.completed_at IS NULL OR julianday(e.completed_at)>=julianday(r.completed_at))))
 ORDER BY ordinal DESC,run_id DESC LIMIT 1`

func cohortIDs(items []object, key string) []string {
	ids := []string{}
	for _, m := range items {
		if id := rawString(m, key); id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

func boundedRecords(tx *sql.Tx, id string, p object, items []object, pruneMessages bool) error {
	runIDs := jsonValue(cohortIDs(items, "runId"))
	nodeRows, err := tx.Query(`WITH RECURSIVE retained(id) AS (
 SELECT value FROM json_each(?2) UNION SELECT node_id FROM orchestration_v2_projection_nodes n
 WHERE thread_id=?1 AND status IN `+liveNodeSQL+` AND NOT (kind='todo_list' AND run_id IS NOT NULL AND NOT EXISTS
 (SELECT 1 FROM orchestration_v2_projection_runs r WHERE r.run_id=n.run_id AND r.status IN `+liveRunSQL+`))
 UNION SELECT root_node_id FROM orchestration_v2_projection_run_attempts WHERE thread_id=?1 AND (status IN `+liveNodeSQL+` OR run_id IN (SELECT value FROM json_each(?3)))
 UNION SELECT json_extract(payload_json,'$.rootNodeId') FROM orchestration_v2_projection_runs WHERE thread_id=?1 AND (status IN `+liveRunSQL+` OR run_id IN (SELECT value FROM json_each(?3)))
 UNION SELECT node_id FROM orchestration_v2_projection_runtime_requests WHERE thread_id=?1 AND status IN ('pending','waiting')
 UNION SELECT parent_node_id FROM orchestration_v2_projection_subagents WHERE thread_id=?1 AND status IN `+liveNodeSQL+`
 UNION SELECT node_id FROM orchestration_v2_projection_provider_turns WHERE thread_id=?1 AND status IN `+liveProviderSQL+`
 UNION SELECT n.parent_node_id FROM orchestration_v2_projection_nodes n JOIN retained ON n.node_id=retained.id WHERE n.thread_id=?1 AND n.parent_node_id IS NOT NULL)
 SELECT id FROM retained WHERE id IS NOT NULL`, id, jsonValue(cohortIDs(items, "nodeId")), runIDs)
	if err != nil {
		return err
	}
	nodes := []string{}
	for nodeRows.Next() {
		var n string
		if err = nodeRows.Scan(&n); err != nil {
			nodeRows.Close()
			return err
		}
		nodes = append(nodes, n)
	}
	err = nodeRows.Err()
	nodeRows.Close()
	if err != nil {
		return err
	}
	var plan, owner, provider, last, shell *string
	err = tx.QueryRow(todoOwnerSQL, id).Scan(&plan, &owner, &provider, &last)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	err = tx.QueryRow(latestShellRunSQL, id).Scan(&shell)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	const runSet = "(SELECT value FROM json_each(?2))"
	const nodeSet = "(SELECT value FROM json_each(?3))"
	const providerSet = "(SELECT value FROM json_each(?4))"
	const turnSet = "(SELECT value FROM json_each(?5))"
	const handoffSet = "(SELECT value FROM json_each(?6))"
	where := map[string]string{
		"runs": "thread_id=?1 AND (status IN " + liveRunSQL + " OR run_id IN " + runSet + ` OR run_id IN (?8,?9)
 OR (?8 IS NOT NULL AND run_id=(SELECT run_id FROM orchestration_v2_projection_runs WHERE thread_id=?1
 AND provider_thread_id IS NOT NULL AND json_extract(payload_json,'$.startedAt') IS NOT NULL ORDER BY ordinal DESC LIMIT 1)))`,
		"attempts":  "thread_id=?1 AND (status IN " + liveNodeSQL + " OR run_id IN " + runSet + ")",
		"nodes":     "thread_id=?1 AND node_id IN " + nodeSet,
		"subagents": "thread_id=?1 AND (status IN " + liveNodeSQL + " OR run_id IN " + runSet + " OR parent_node_id IN " + nodeSet + ")",
		"providerSessions": `provider_session_id IN (SELECT provider_session_id FROM orchestration_v2_projection_provider_session_bindings WHERE thread_id=?1) AND (status IN ` + liveProviderSQL + `
 OR provider_session_id IN (SELECT provider_session_id FROM orchestration_v2_projection_provider_threads WHERE provider_thread_id IN ` + providerSet + "))",
		"providerThreads":  "(thread_id=?1 AND (status='active' OR provider_thread_id=?10)) OR provider_thread_id IN " + providerSet + " OR owner_node_id IN " + nodeSet,
		"providerTurns":    "thread_id=?1 AND (status IN " + liveProviderSQL + " OR node_id IN " + nodeSet + " OR provider_turn_id IN " + turnSet + ")",
		"runtimeRequests":  "thread_id=?1 AND (status IN ('pending','waiting') OR node_id IN " + nodeSet + " OR provider_turn_id IN " + turnSet + ")",
		"messages":         "thread_id=?1 AND (message_id IN (SELECT value FROM json_each(?11)) OR run_id IN (SELECT run_id FROM orchestration_v2_projection_runs WHERE thread_id=?1 AND status IN " + liveRunSQL + "))",
		"plans":            `thread_id=?1 AND ((status='active' AND NOT (kind='todo_list' AND run_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM orchestration_v2_projection_runs r WHERE r.run_id=orchestration_v2_projection_plans.run_id AND r.status IN ` + liveRunSQL + `))) OR plan_id=?7 OR plan_id IN (SELECT value FROM json_each(?12)))`,
		"checkpointScopes": "thread_id=?1 AND (kind='manual' OR run_id IN " + runSet + " OR node_id IN " + nodeSet + ")",
		"checkpoints":      `thread_id=?1 AND (status IN ('pending','capturing') OR (run_id IS NULL AND ordinal_within_scope=0 AND status='ready') OR checkpoint_id=(SELECT checkpoint_id FROM orchestration_v2_projection_checkpoints WHERE thread_id=?1 AND status='ready' AND app_run_ordinal IS NOT NULL ORDER BY app_run_ordinal DESC LIMIT 1) OR checkpoint_id IN (SELECT value FROM json_each(?13)) OR run_id IN ` + runSet + " OR node_id IN " + nodeSet + ")",
		"contextHandoffs":  "thread_id=?1 AND (status IN ('pending','ready') OR context_handoff_id IN " + handoffSet + ")",
		"contextTransfers": "(source_thread_id=?1 OR target_thread_id=?1) AND (status IN ('pending','running','waiting') OR target_run_id IN " + runSet + " OR json_extract(payload_json,'$.contextHandoffId') IN " + handoffSet + ")",
	}
	args := []any{id, runIDs, jsonValue(nodes), jsonValue(cohortIDs(items, "providerThreadId")), jsonValue(cohortIDs(items, "providerTurnId")), jsonValue(cohortIDs(items, "contextHandoffId")), plan, owner, shell, provider, jsonValue(cohortIDs(items, "messageId")), jsonValue(cohortIDs(items, "planId")), jsonValue(cohortIDs(items, "checkpointId")), last}
	for _, c := range collections {
		if c.field == "messages" && pruneMessages {
			p["messages"] = []object{}
			continue
		}
		if c.field == "turnItems" {
			continue
		}
		sort := c.sort
		if c.field == "plans" {
			sort = "CASE WHEN plan_id=?7 THEN ?14 ELSE plan_id END,plan_id=?7"
		}
		// Each predicate uses a different subset of the same positional parameters.
		query := "WITH args AS (SELECT ?14) SELECT payload_json FROM orchestration_v2_projection_" + c.table + " WHERE " + where[c.field] + " ORDER BY " + sort
		rows, err := storedObjects(tx, c.schema, query, args...)
		if err != nil {
			return err
		}
		p[c.field] = rows
	}
	return nil
}

// Select off-window anchors by key before decoding any message bodies.
func readWindowMessages(tx *sql.Tx, p object, items []object) ([]object, error) {
	t := asObject(p["thread"])
	native := t["creationSource"] == "provider" && asObject(t["lineage"])["relationshipToParent"] == "subagent"
	messages := cohortIDs(items, "messageId")
	runs := p["runs"].([]object)
	visible := map[string]bool{}
	for _, id := range cohortIDs(items, "runId") {
		visible[id] = true
	}
	var active, replies []string
	for _, pt := range p["providerThreads"].([]object) {
		replies = append(replies, cohortIDs(providerRows(pt["pendingBackgroundTasks"]), "runId")...)
	}
	replies = append(replies, cohortIDs(p["checkpoints"].([]object), "runId")...)
	messages = append(messages, cohortIDs(p["contextHandoffs"].([]object), "summaryMessageId")...)
	for i, r := range runs {
		id := rawString(r, "id")
		if activeRun(r) {
			active = append(active, id)
		}
		if activeRun(r) || i == len(runs)-1 {
			replies = append(replies, id)
		}
		if visible[id] {
			messages = append(messages, rawString(r, "userMessageId"))
		}
		if id := rawString(asObject(asObject(r["delegatedCompletion"])["delivery"]), "messageId"); id != "" {
			messages = append(messages, id)
		}
	}
	const query = `WITH wanted(id) AS (
 SELECT value FROM json_each(?2)
 UNION SELECT message_id FROM (SELECT message_id FROM orchestration_v2_projection_messages WHERE thread_id=?1 AND role='user' ORDER BY updated_at DESC,message_id DESC LIMIT 1)
 UNION SELECT message_id FROM (SELECT message_id FROM orchestration_v2_projection_messages WHERE ?5 AND thread_id=?1 AND role='user' ORDER BY created_at,message_id LIMIT 1)
 UNION SELECT json_extract(r.payload_json,'$.userMessageId') FROM json_each(?3) x JOIN orchestration_v2_projection_runs r ON r.run_id=x.value AND r.thread_id=?1
 UNION SELECT (SELECT m.message_id FROM orchestration_v2_projection_messages m WHERE m.thread_id=?1 AND m.run_id=x.value AND m.role='assistant' AND m.streaming=0 ORDER BY m.created_at DESC,m.message_id DESC LIMIT 1) FROM json_each(?3) x
 UNION SELECT m.message_id FROM json_each(?4) x JOIN orchestration_v2_projection_messages m ON m.run_id=x.value AND m.thread_id=?1 WHERE m.streaming=1 OR m.role='user')
 SELECT m.payload_json FROM wanted JOIN orchestration_v2_projection_messages m ON m.message_id=wanted.id WHERE m.thread_id=?1 ORDER BY m.created_at,m.message_id`
	return storedObjects(tx, "OrchestrationV2ConversationMessageJson", query, rawString(t, "id"), jsonValue(messages), jsonValue(replies), jsonValue(active), native)
}
