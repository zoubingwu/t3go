package server

import (
	"database/sql/driver"

	"modernc.org/sqlite"
)

// A newer queued run can hide the last executed run. A usage-limit error
// keeps that failed run visible until the provider reports a different error.
func init() {
	sqlite.MustRegisterDeterministicScalarFunction("t3_usage_limit", 2, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		raw, _ := args[0].(string)
		if raw == "" {
			return int64(0), nil
		}
		item, _ := decodeStoredJSON("OrchestrationV2TurnItemJson", []byte(raw)).(object)
		failure := asObject(item["failure"])
		if item["type"] == "error" && failure["class"] == "usage_limit" && (args[1] == nil || args[1] == failure["message"]) {
			return int64(1), nil
		}
		return int64(0), nil
	})
}

const idleShellMessage = `(m.role='user'
 AND lower(trim(json_extract(m.payload_json,'$.text'),char(9,10,11,12,13,32,160,5760,8192,8193,8194,8195,8196,8197,8198,8199,8200,8201,8202,8232,8233,8239,8287,12288,65279)))='/compact'
 AND coalesce(json_array_length(m.payload_json,'$.attachments'),0)=0 AND (json_extract(m.payload_json,'$.idleCompaction') IS NOT NULL
 OR (json_extract(m.payload_json,'$.createdBy')='agent' AND json_extract(m.payload_json,'$.creationSource')='server')))`

// The shell skips successful maintenance and queued work held until a later run.
// A cancelled run that never started must not hide an earlier run that outlived it.
func silentShellRun(alias string) string {
	return `(` + alias + `.status <> 'failed' AND EXISTS (
 SELECT 1 FROM orchestration_v2_projection_messages m WHERE m.message_id=json_extract(` + alias + `.payload_json,'$.userMessageId') AND ` + idleShellMessage + `)
 AND NOT EXISTS (SELECT 1 FROM orchestration_v2_projection_turn_items i WHERE i.thread_id=` + alias + `.thread_id AND i.run_id=` + alias + `.run_id AND i.type='compaction' AND i.status='failed'))`
}

var latestVisibleRun = `SELECT c.run_id FROM orchestration_v2_projection_runs c WHERE c.thread_id=t.thread_id
 AND NOT(c.status='queued' AND json_extract(c.payload_json,'$.queueHeld') IS 1)
 AND NOT(c.status='cancelled' AND json_extract(c.payload_json,'$.startedAt') IS NULL AND c.completed_at IS NOT NULL AND EXISTS (
 SELECT 1 FROM orchestration_v2_projection_runs e WHERE e.thread_id=c.thread_id AND e.ordinal<c.ordinal AND e.status<>'queued' AND NOT ` + silentShellRun("e") + `
 AND (e.completed_at IS NULL OR julianday(e.completed_at)>=julianday(c.completed_at))))
 AND NOT ` + silentShellRun("c") + ` ORDER BY c.ordinal DESC,c.run_id DESC LIMIT 1`

const latestProviderError = `SELECT json_extract(s.payload_json,'$.lastError') FROM orchestration_v2_projection_provider_session_bindings binding
 CROSS JOIN orchestration_v2_projection_provider_sessions s ON s.provider_session_id=binding.provider_session_id
 WHERE binding.thread_id=t.thread_id AND s.provider_instance_id=t.provider_instance_id
 ORDER BY s.updated_at DESC,s.provider_session_id DESC LIMIT 1`

const blockingUsageRun = `SELECT b.run_id FROM orchestration_v2_projection_runs b
WHERE b.run_id=(SELECT e.run_id FROM orchestration_v2_projection_runs e WHERE e.thread_id=t.thread_id
 AND e.status<>'queued' AND NOT(e.status='cancelled' AND json_extract(e.payload_json,'$.startedAt') IS NULL)
 ORDER BY e.completed_at IS NULL DESC,e.completed_at DESC,e.ordinal DESC,e.run_id DESC LIMIT 1)
AND b.status='failed' AND t3_usage_limit(
 (SELECT i.payload_json FROM orchestration_v2_projection_turn_items i WHERE i.thread_id=b.thread_id AND i.run_id=b.run_id
 AND i.type='error' AND i.status='failed' AND i.node_id IS json_extract(b.payload_json,'$.rootNodeId')
 ORDER BY i.updated_at DESC,i.ordinal DESC,i.turn_item_id DESC LIMIT 1),
 (` + latestProviderError + `))`

var presentedShellRun = "SELECT COALESCE((" + blockingUsageRun + "),(" + latestVisibleRun + "))"
