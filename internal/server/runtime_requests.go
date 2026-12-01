package server

import (
	"database/sql"
	"strings"
)

// Persisted user questions can be answered by message after their provider callback disappears.
func recoverRuntimeRequests(tx *sql.Tx, thread, ts, trigger string) ([]threadChange, []string, error) {
	requests, err := storedObjects(tx, "OrchestrationV2RuntimeRequestJson", `SELECT payload_json
 FROM orchestration_v2_projection_runtime_requests WHERE thread_id=? AND status='pending'
 ORDER BY created_at,runtime_request_id`, thread)
	if err != nil || len(requests) == 0 {
		return nil, nil, err
	}
	items, err := storedObjects(tx, "OrchestrationV2TurnItemJson", `SELECT i.payload_json
 FROM orchestration_v2_projection_turn_items i JOIN orchestration_v2_projection_runtime_requests q
 ON q.thread_id=i.thread_id AND q.runtime_request_id=json_extract(i.payload_json,'$.requestId') AND q.node_id=i.node_id
 JOIN orchestration_v2_projection_threads t ON t.thread_id=i.thread_id
 WHERE i.thread_id=? AND i.type='user_input_request' AND i.status IN ('pending','running','waiting')
 AND q.kind='user_input' AND q.status='pending' AND json_extract(q.payload_json,'$.responseCapability.type')='live'
 AND NOT (json_extract(t.payload_json,'$.lineage.relationshipToParent') IS 'subagent' AND json_extract(t.payload_json,'$.creationSource') IS 'provider')`, thread)
	if err != nil {
		return nil, nil, err
	}
	usable := map[any]bool{}
	for _, item := range items {
		questions, _ := item["questions"].([]any)
		if len(questions) == 0 {
			continue
		}
		answeredByMessage := true
		for _, question := range questions {
			q, _ := question.(object)
			if strings.Trim(rawString(q, "question"), jsWhitespace) == "" {
				answeredByMessage = false
				break
			}
		}
		if answeredByMessage {
			usable[item["requestId"]] = true
		}
	}
	var converted, closed []threadChange
	var protected []string
	status, action := "expired", "restarted"
	if trigger == "shutdown" {
		status, action = "cancelled", "shut down"
	}
	for _, r := range requests {
		meta := changeMeta(nil, r["nodeId"], nil, nil)
		change := threadChange{"runtime-request.updated", ts, r, meta, nil}
		capability, _ := r["responseCapability"].(object)
		switch {
		case capability["type"] == "message":
			protected = append(protected, rawString(r, "nodeId"))
		case usable[r["id"]]:
			protected = append(protected, rawString(r, "nodeId"))
			r["responseCapability"] = object{"type": "message"}
			converted = append(converted, change)
		default:
			r["status"], r["resolvedAt"] = status, ts
			r["responseCapability"] = object{"type": "not_resumable", "reason": "The server " + action + " before this runtime request was resolved."}
			closed = append(closed, change)
		}
	}
	return append(converted, closed...), protected, nil
}
