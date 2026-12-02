package server

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
)

// Until the first assistant message, the provider turn has only a local attempt ID.
func claudeTurnCursor(turn object) string {
	ref := asObject(turn["nativeTurnRef"])
	cursor := rawString(ref, "nativeId")
	if ref["driver"] != "claudeAgent" || strings.HasPrefix(cursor, "turn:") {
		return ""
	}
	return cursor
}

func (r *conversationRewind) rewindClaude(s *Server) error {
	p, turn := r.point.provider, r.point.turn
	if rawString(asObject(p["nativeThreadRef"]), "nativeId") == "" {
		return fmt.Errorf("Provider thread %s is missing a native Claude session id.", p["id"])
	}
	meta := asObject(p["nativeMetadata"])
	cursor := claudeTurnCursor(turn)
	if r.point.ordinal == 0 {
		cursor = rawString(meta, "forkHeadMessageId")
		if cursor == "" {
			native, ts := uuid.NewString(), now()
			r.point.provider = object{
				"id": "provider-thread:provider:claudeAgent:native-thread:" + native, "driver": "claudeAgent",
				"appThreadId": p["appThreadId"], "ownerNodeId": p["ownerNodeId"], "providerInstanceId": p["providerInstanceId"],
				"providerSessionId": p["providerSessionId"], "nativeThreadRef": object{"driver": "claudeAgent", "strength": "strong", "nativeId": native},
				"nativeConversationHeadRef": nil, "status": "idle", "firstRunOrdinal": nil, "lastRunOrdinal": nil, "handoffIds": p["handoffIds"], "forkedFrom": p["forkedFrom"],
				"createdAt": ts, "updatedAt": ts,
			}
			return nil
		}
	} else if cursor == "" && r.count > 0 {
		// A standalone /compact retains the previous assistant cursor.
		var prev sql.NullString
		err := s.exportReaders.QueryRowContext(s.ctx, `SELECT json_extract(prev.payload_json,'$.nativeTurnRef.nativeId')
 FROM orchestration_v2_projection_runs target
 JOIN orchestration_v2_projection_messages m ON m.message_id=json_extract(target.payload_json,'$.userMessageId') AND m.thread_id=target.thread_id
 JOIN orchestration_v2_projection_provider_turns prev ON prev.provider_thread_id=?3 AND prev.ordinal<?4
 WHERE target.thread_id=?1 AND target.ordinal=?2 AND m.role='user'
 AND lower(trim(json_extract(m.payload_json,'$.text')))='/compact' AND coalesce(json_array_length(m.payload_json,'$.attachments'),0)=0
 AND NOT EXISTS (SELECT 1 FROM orchestration_v2_projection_run_attempts a JOIN orchestration_v2_projection_runs r USING(run_id) WHERE a.attempt_id=prev.run_attempt_id AND r.status='rolled_back')
 ORDER BY prev.ordinal DESC LIMIT 1`, r.thread["id"], r.point.ordinal, p["id"], turn["ordinal"]).Scan(&prev)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		cursor = prev.String
		if cursor == "" || strings.HasPrefix(cursor, "turn:") {
			return fmt.Errorf("Cannot roll back Claude thread %s to provider turn %s: no SDK assistant message cursor was recorded for that turn.", p["id"], turn["id"])
		}
	}
	delete(meta, "claudeDeliveredAppContext")
	p["status"], p["nativeConversationHeadRef"] = "idle", nil
	if cursor != "" {
		p["nativeConversationHeadRef"] = object{"driver": "claudeAgent", "strength": "weak", "nativeId": cursor}
	}
	return nil
}
