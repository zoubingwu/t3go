package server

import (
	"database/sql"
	"errors"
	"maps"
	"strings"
)

// Read selection metadata independently of the payloads. Loading an older page must
// neither decode unrelated tool output nor fail on an unrelated invalid record.
const historyIndexSQL = `SELECT json_object('id',i.turn_item_id,'threadId',i.thread_id,'runId',i.run_id,
 'nodeId',i.node_id,'parentItemId',i.parent_item_id,'ordinal',i.ordinal,'type',i.type,'status',i.status,
 'inputIntent',CASE WHEN i.type='user_message' THEN json_extract(i.payload_json,'$.inputIntent') END,
 'createdBy',CASE WHEN i.type='user_message' THEN json_extract(i.payload_json,'$.createdBy') END,
 'messageId',CASE WHEN i.type IN ('user_message','assistant_message') THEN json_extract(i.payload_json,'$.messageId') END,
`
const historyIndexTail = `'runStatus',r.status,'attemptId',a.attempt_id,'attemptStatus',a.status,'persistentOutput',json(CASE WHEN i.inline_work_output=1 THEN 'true' ELSE 'false' END))
 FROM orchestration_v2_projection_turn_items i
 LEFT JOIN orchestration_v2_projection_runs r ON r.run_id=i.run_id
 LEFT JOIN orchestration_v2_projection_nodes n ON n.node_id=i.node_id
 LEFT JOIN orchestration_v2_projection_run_attempts a ON a.attempt_id=(SELECT attempt_id FROM orchestration_v2_projection_run_attempts
 WHERE run_id=i.run_id AND root_node_id=coalesce(n.root_node_id,i.node_id) ORDER BY attempt_ordinal DESC LIMIT 1)
 WHERE i.thread_id=?1 ORDER BY i.ordinal,i.turn_item_id`

const foldIndexFields = `
 'foldText',CASE WHEN i.type='assistant_message' THEN CASE
  WHEN length(json_extract(i.payload_json,'$.text'))<=400 THEN json_extract(i.payload_json,'$.text')
  WHEN length(trim(json_extract(i.payload_json,'$.text'),?2))<=400 THEN trim(json_extract(i.payload_json,'$.text'),?2) ELSE ?3 END END,
 'phase',CASE WHEN i.type='assistant_message' THEN json_extract(i.payload_json,'$.phase') END,
 'delivery',CASE WHEN i.type='assistant_message' THEN json_extract(i.payload_json,'$.delivery') END,
 'stream',CASE WHEN i.type='assistant_message' THEN json_extract(i.payload_json,'$.streaming') END,
 'attached',i.type='assistant_message' AND (coalesce(json_array_length(i.payload_json,'$.attachments'),0)>0 OR EXISTS(
 SELECT 1 FROM orchestration_v2_projection_messages m WHERE m.thread_id=i.thread_id AND m.message_id=json_extract(i.payload_json,'$.messageId') AND json_array_length(m.payload_json,'$.attachments')>0)),
 'workflowAgent',i.type='subagent' AND EXISTS(SELECT 1 FROM orchestration_v2_projection_subagents a WHERE a.thread_id=i.thread_id AND a.subagent_id=json_extract(i.payload_json,'$.subagentId') AND json_type(a.payload_json,'$.workflow') IS NOT NULL),
 'toolName',CASE WHEN i.type='dynamic_tool' THEN json_extract(i.payload_json,'$.toolName') END,
 'answered',i.type='user_input_request' AND json_type(i.payload_json,'$.questionAnswer') IS NOT NULL,
 'prep',i.type='command_execution' AND json_extract(i.payload_json,'$.input')='Preparing workspace',`

func readHistoryIndex(tx *sql.Tx, id string, seen map[string]bool) (object, error) {
	return readHistoryIndexMode(tx, id, seen, false)
}

func readHistoryIndexMode(tx *sql.Tx, id string, seen map[string]bool, fold bool) (object, error) {
	var raw []byte
	if err := tx.QueryRow("SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id=?", id).Scan(&raw); err != nil {
		return nil, err
	}
	thread, _ := decodeStoredJSON("OrchestrationV2AppThreadJson", raw).(object)
	if thread == nil {
		return nil, &projectionSchemaError{"OrchestrationV2AppThreadJson", raw}
	}
	p := object{"thread": thread, "messages": []object{}}
	for _, field := range []struct{ key, sql string }{
		{"runs", `SELECT json_object('id',run_id,'status',status,'ordinal',ordinal,'startedAt',json_extract(payload_json,'$.startedAt')) FROM orchestration_v2_projection_runs WHERE thread_id=?`},
		{"attempts", `SELECT json_object('runId',run_id,'rootNodeId',root_node_id,'status',status) FROM orchestration_v2_projection_run_attempts WHERE thread_id=?`},
		{"turnItems", historyIndexSQL + historyIndexTail},
	} {
		params := []any{id}
		if field.key == "turnItems" && fold {
			field.sql = historyIndexSQL + foldIndexFields + historyIndexTail
			params = append(params, jsWhitespace, strings.Repeat("x", 400))
		}
		values, err := objects(tx, field.sql, params...)
		if err != nil {
			return nil, err
		}
		p[field.key] = values
	}
	if err := buildTimeline(tx, p, seen, func(tx *sql.Tx, id string, seen map[string]bool) (object, error) {
		return readHistoryIndexMode(tx, id, seen, fold)
	}); err != nil {
		return nil, err
	}
	return p, nil
}

type historySource struct {
	Thread string `json:"t"`
	Item   string `json:"i"`
}

func historySourceOf(row object) historySource {
	return historySource{rawString(row, "sourceThreadId"), rawString(row, "sourceItemId")}
}

func materializeHistory(tx *sql.Tx, rows []object) ([]object, error) {
	if len(rows) == 0 {
		return []object{}, nil
	}
	sources := make([]historySource, 0, len(rows))
	for _, r := range rows {
		if item := r["item"].(object); item["threadId"] == r["sourceThreadId"] {
			sources = append(sources, historySourceOf(r))
		}
	}
	payloads, err := storedObjects(tx, "OrchestrationV2TurnItemJson", `SELECT i.payload_json FROM json_each(?) w
 JOIN orchestration_v2_projection_turn_items i ON i.thread_id=json_extract(w.value,'$.t') AND i.turn_item_id=json_extract(w.value,'$.i')`, jsonValue(sources))
	if err != nil {
		return nil, err
	}
	bySource := map[historySource]object{}
	for _, item := range payloads {
		bySource[historySource{rawString(item, "threadId"), rawString(item, "id")}] = item
	}
	out := make([]object, len(rows))
	for i, r := range rows {
		item := r["item"].(object)
		if item["threadId"] == r["sourceThreadId"] {
			record := bySource[historySourceOf(r)]
			if record == nil {
				return nil, errors.New("missing history row")
			}
			if dep, ok := item["deferredWork"]; ok {
				record = maps.Clone(record)
				record["deferredWork"] = dep
			}
			item = record
		}
		out[i] = maps.Clone(r)
		out[i]["item"] = wireItem(item)
	}
	return out, nil
}
