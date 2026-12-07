package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

type restartCandidate struct {
	Thread, Run, Project string
}

func continueAfterUpdate(settings object, project string) bool {
	if value, ok := asObject(asObject(settings[projectOverrides])[project])["continueThreadsAfterServerUpdate"].(bool); ok {
		return value
	}
	return settings["continueThreadsAfterServerUpdate"] != false
}

func (s *Server) restartManifest() string {
	return filepath.Join(s.Base, "runtime", "go-restart-continuations.json")
}

func (s *Server) recordUpdateContinuations() {
	if _, err := os.Stat(filepath.Join(s.Base, "runtime", "desktop-update-restart")); err != nil {
		return
	}
	settings, err := s.runtimeSettings()
	if err != nil {
		return
	}
	rows, err := s.db.Query(`SELECT r.thread_id,r.run_id,t.project_id
		FROM orchestration_v2_projection_runs r JOIN orchestration_v2_projection_threads t ON t.thread_id=r.thread_id
		WHERE r.status='running' AND t.deleted_at IS NULL AND t.archived_at IS NULL
		AND json_extract(r.payload_json,'$.restartContinuationOfRunId') IS NULL
		AND EXISTS (SELECT 1 FROM orchestration_v2_projection_provider_turns p WHERE p.thread_id=r.thread_id
			AND p.run_attempt_id=json_extract(r.payload_json,'$.activeAttemptId') AND p.status='running')`)
	if err != nil {
		return
	}
	defer rows.Close()
	var entries []restartCandidate
	for rows.Next() {
		var row restartCandidate
		if rows.Scan(&row.Thread, &row.Run, &row.Project) == nil && continueAfterUpdate(settings, row.Project) {
			entries = append(entries, row)
		}
	}
	if rows.Err() == nil {
		_ = writeConfigFileAtomically(s.restartManifest(), []byte(jsonValue(entries)))
	}
}

func (s *Server) resumeAfterUpdate() {
	file := s.restartManifest()
	info, err := os.Stat(file)
	if err != nil {
		return
	}
	raw, err := os.ReadFile(file)
	var entries []restartCandidate
	if err != nil || json.Unmarshal(raw, &entries) != nil {
		return
	}
	if time.Since(info.ModTime()) < time.Hour {
		settings, err := s.runtimeSettings()
		if err != nil {
			return
		}
		for _, row := range entries {
			if s.ctx.Err() != nil {
				return
			}
			if !continueAfterUpdate(settings, row.Project) {
				continue
			}
			const text = "Continue where you left off. Your last turn was cut short, so a command or other action it started may have finished or may still be running. Before you repeat one that changes state, confirm it did not take effect and is not still running; if you cannot tell, say so instead of repeating it."
			_, _ = s.beginTurn(object{"type": "message.dispatch", "threadId": row.Thread,
				"commandId": "command:restart-continuation:" + row.Run, "messageId": "message:restart-continuation:" + row.Run,
				"text": text, "attachments": []any{}, "createdBy": "agent", "creationSource": "server",
				"notification":               object{"source": object{"kind": "system"}, "outcome": "updated", "summary": "T3 Code restarted and resumed this turn", "detail": text},
				"restartContinuationOfRunId": row.Run, "backgroundAfterRun": row.Run, "backgroundRunStatus": "cancelled",
				"dispatchMode": object{"type": "start_immediately"}})
		}
	}
	_ = os.Remove(file)
}
