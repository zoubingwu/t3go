package server

import (
	"database/sql"
	"errors"
	"slices"
)

type taskChild struct {
	thread         object
	runs           []object
	hasWork        bool
	checkedRestart bool
}

const liveTaskItems = " AND status IN ('pending','running','waiting')"
const stopWorkItemsSQL = "SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND type IN ('command_execution','dynamic_tool','subagent')" + liveTaskItems + taskOrder

func (c sidebarCommand) readTaskChild(tx *sql.Tx, id string, inspectWork bool) (child *taskChild, err error) {
	c.thread = id
	collection := false
	defer func() {
		var schema *projectionSchemaError
		if errors.As(err, &schema) {
			err = c.schemaFailure(schema, collection)
		}
	}()
	threads, err := storedObjects(tx, "OrchestrationV2AppThreadJson", "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id=?", id)
	if err != nil || len(threads) == 0 {
		return nil, err
	}
	collection = true
	runs, err := storedObjects(tx, "OrchestrationV2RunJson", taskRunsSQL, id)
	if err != nil {
		return nil, err
	}
	child = &taskChild{thread: threads[0], runs: runs}
	if !inspectWork {
		return child, nil
	}
	providers, err := storedObjects(tx, "OrchestrationV2ProviderThreadJson", taskProvidersSQL, id)
	if err != nil {
		return nil, err
	}
	requests, err := storedObjects(tx, "OrchestrationV2RuntimeRequestJson", "SELECT payload_json FROM orchestration_v2_projection_runtime_requests WHERE thread_id=? ORDER BY created_at,runtime_request_id", id)
	if err != nil {
		return nil, err
	}
	items, err := storedObjects(tx, "OrchestrationV2TurnItemJson", stopWorkItemsSQL, id)
	if err != nil {
		return nil, err
	}
	child.hasWork = len(items) > 0 || slices.ContainsFunc(runs, activeRun) || recordWithField(requests, "status", "pending") != nil || slices.ContainsFunc(providers, func(p object) bool {
		return p["status"] == "active" || len(arrayField(p, "pendingBackgroundTasks")) > 0
	})
	return child, nil
}

func (c sidebarCommand) checkTaskRestart(tx *sql.Tx, child *taskChild) error {
	child.checkedRestart = true
	rows, err := tx.Query(`SELECT e.effect_id,e.payload_json,e.status FROM orchestration_v2_projection_runs r
		JOIN orchestration_v2_effect_outbox e ON e.effect_id='effect:restart-continuation:'||r.run_id
		WHERE r.thread_id=? ORDER BY r.ordinal`, child.thread["id"])
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, status string
		var raw []byte
		if err := rows.Scan(&id, &raw, &status); err != nil {
			return err
		}
		const schema = "OrchestrationEffectRequestV2"
		if decodeStoredJSON(schema, raw) == nil {
			detail := (&projectionSchemaError{schema, raw}).detail()
			cause := namedCause("EffectOutboxError", "Orchestration effect outbox get failed for "+id+".", namedCause("SchemaError", detail, nil))
			return c.failure(namedCause("OrchestratorProjectionError", "Failed to load orchestration projection for thread "+c.thread+".", cause), detail)
		}
		if status == "pending" || status == "running" {
			child.hasWork = true
			break
		}
	}
	return rows.Err()
}

func (c sidebarCommand) cancelIdleOrphans(tx *sql.Tx, changes []threadChange, ts string, tasks, items []object) ([]threadChange, error) {
	var err error
	if tasks == nil {
		tasks, err = storedObjects(tx, "OrchestrationV2SubagentJson", taskListSQL, c.thread)
		if err != nil {
			return nil, err
		}
		items, err = storedObjects(tx, "OrchestrationV2TurnItemJson", taskCardsSQL+liveTaskItems+taskOrder, c.thread)
		if err != nil {
			return nil, err
		}
	}
	children := make(map[string]*taskChild)
	var nodes []object
	var repairs []threadChange
	updated := make(map[string]object)
	for _, change := range changes {
		if change.kind == "subagent.updated" {
			updated[rawString(change.payload, "id")] = change.payload
		}
	}
	for _, task := range tasks {
		if pending := updated[rawString(task, "id")]; pending != nil {
			task = pending
		}
		id := rawString(task, "childThreadId")
		if task["origin"] != "app_owned" || id == "" || !openWork(task) {
			continue
		}
		child, found := children[id]
		if !found {
			child, err = c.readTaskChild(tx, id, true)
			if err != nil {
				return nil, err
			}
			children[id] = child
		}
		if child == nil || child.hasWork {
			continue
		}
		lineage := asObject(child.thread["lineage"])
		if lineage["parentThreadId"] != c.thread || lineage["relationshipToParent"] != "subagent" || childOwnsTask(child.thread, child.runs, task) {
			continue
		}
		if !child.checkedRestart && len(child.runs) > 0 {
			if err := c.checkTaskRestart(tx, child); err != nil {
				return nil, err
			}
			if child.hasWork {
				continue
			}
		}
		if nodes == nil {
			nodes, err = storedObjects(tx, "OrchestrationV2ExecutionNodeJson", taskNodesSQL+nodeOrder, c.thread)
			if err != nil {
				return nil, err
			}
		}
		repairs = append(repairs, appTaskChanges(cancelledTask(task, ts), nodes, items, ts)...)
	}
	return repairs, nil
}
