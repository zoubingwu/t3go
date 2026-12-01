package server

import (
	"database/sql"
	"fmt"
	"maps"
)

// Lifecycle events can be planned before an output submission or a background-work update.
// Keep those fields from the committed row when applying the later lifecycle event.
var runLifecyclePayload = func() string {
	payload := "excluded.payload_json"
	for _, path := range []string{"$.delegatedCompletion", "$.restartCancelledBackgroundWork", "$.explicitQueue"} {
		payload = fmt.Sprintf("CASE WHEN json_type(excluded.payload_json,'%[1]s') IS NULL AND json_type(payload_json,'%[1]s') IS NOT NULL THEN json_set(%[2]s,'%[1]s',payload_json -> '%[1]s') ELSE %[2]s END", path, payload)
	}
	return fmt.Sprintf("CASE WHEN json_type(payload_json,'$.output') IS NOT NULL THEN json_set(%[1]s,'$.output',json_extract(payload_json,'$.output')) ELSE %[1]s END", payload)
}()

// These projections share the transaction with the event batch and the caller's receipt.
func storeRun(tx *sql.Tx, p object) error {
	_, err := tx.Exec(`INSERT INTO orchestration_v2_projection_runs(run_id,thread_id,ordinal,provider,provider_instance_id,provider_thread_id,status,requested_at,completed_at,payload_json)
 VALUES(?,?,?,?,?,?,?,?,?,?) ON CONFLICT(run_id) DO UPDATE SET thread_id=excluded.thread_id,requested_at=excluded.requested_at,ordinal=excluded.ordinal,provider=excluded.provider,provider_instance_id=excluded.provider_instance_id,provider_thread_id=excluded.provider_thread_id,status=excluded.status,completed_at=excluded.completed_at,payload_json=`+runLifecyclePayload, p["id"], p["threadId"], p["ordinal"], p["providerInstanceId"], p["providerInstanceId"], p["providerThreadId"], p["status"], p["requestedAt"], p["completedAt"], jsonValue(p))
	return err
}

func storeMessage(tx *sql.Tx, p object) error {
	_, err := tx.Exec(`INSERT INTO orchestration_v2_projection_messages(message_id,thread_id,run_id,node_id,role,streaming,created_at,updated_at,payload_json,search_text) VALUES(?,?,?,?,?,?,?,?,?,?)
 ON CONFLICT(message_id) DO UPDATE SET thread_id=excluded.thread_id,run_id=excluded.run_id,node_id=excluded.node_id,role=excluded.role,streaming=excluded.streaming,created_at=excluded.created_at,updated_at=excluded.updated_at,payload_json=excluded.payload_json,search_text=excluded.search_text`, p["id"], p["threadId"], p["runId"], p["nodeId"], p["role"], p["streaming"], p["createdAt"], p["updatedAt"], jsonValue(p), messageSearchText(rawString(p, "text")))
	return err
}

func storeAttempt(tx *sql.Tx, thread string, p object) error {
	_, err := tx.Exec(`INSERT INTO orchestration_v2_projection_run_attempts(attempt_id,thread_id,run_id,attempt_ordinal,root_node_id,provider,provider_instance_id,provider_thread_id,provider_turn_id,status,payload_json) VALUES(?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(attempt_id) DO UPDATE SET thread_id=excluded.thread_id,run_id=excluded.run_id,attempt_ordinal=excluded.attempt_ordinal,root_node_id=excluded.root_node_id,status=excluded.status,provider=excluded.provider,provider_instance_id=excluded.provider_instance_id,provider_thread_id=excluded.provider_thread_id,provider_turn_id=excluded.provider_turn_id,payload_json=excluded.payload_json`, p["id"], thread, p["runId"], p["attemptOrdinal"], p["rootNodeId"], p["providerInstanceId"], p["providerInstanceId"], p["providerThreadId"], p["providerTurnId"], p["status"], jsonValue(p))
	return err
}

func storeNode(tx *sql.Tx, p object) error {
	_, err := tx.Exec(`INSERT INTO orchestration_v2_projection_nodes(node_id,thread_id,run_id,parent_node_id,root_node_id,kind,status,provider_thread_id,provider_turn_id,started_at,completed_at,payload_json) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)
 ON CONFLICT(node_id) DO UPDATE SET thread_id=excluded.thread_id,run_id=excluded.run_id,parent_node_id=excluded.parent_node_id,root_node_id=excluded.root_node_id,kind=excluded.kind,status=excluded.status,provider_thread_id=excluded.provider_thread_id,provider_turn_id=excluded.provider_turn_id,started_at=excluded.started_at,completed_at=excluded.completed_at,payload_json=excluded.payload_json`, p["id"], p["threadId"], p["runId"], p["parentNodeId"], p["rootNodeId"], p["kind"], p["status"], p["providerThreadId"], p["providerTurnId"], p["startedAt"], p["completedAt"], jsonValue(p))
	return err
}

func providerThreadDefaults(p object) object {
	stored := maps.Clone(p)
	if stored["pendingBackgroundTasks"] == nil {
		stored["pendingBackgroundTasks"] = []any{}
	}
	for _, k := range []string{"contextUsage", "nativeMetadata", "goal"} {
		if _, ok := stored[k]; !ok {
			stored[k] = nil
		}
	}
	return stored
}

func storeProviderThread(tx *sql.Tx, p object) error {
	_, err := tx.Exec(`INSERT INTO orchestration_v2_projection_provider_threads(provider_thread_id,thread_id,owner_node_id,provider,provider_session_id,status,first_run_ordinal,last_run_ordinal,updated_at,payload_json,driver,provider_instance_id) VALUES(?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(provider_thread_id) DO UPDATE SET thread_id=excluded.thread_id,owner_node_id=excluded.owner_node_id,provider=excluded.provider,driver=excluded.driver,provider_instance_id=excluded.provider_instance_id,provider_session_id=excluded.provider_session_id,status=excluded.status,first_run_ordinal=excluded.first_run_ordinal,last_run_ordinal=excluded.last_run_ordinal,updated_at=excluded.updated_at,payload_json=excluded.payload_json`, p["id"], p["appThreadId"], p["ownerNodeId"], p["providerInstanceId"], p["providerSessionId"], p["status"], p["firstRunOrdinal"], p["lastRunOrdinal"], p["updatedAt"], jsonValue(providerThreadDefaults(p)), p["driver"], p["providerInstanceId"])
	return err
}
