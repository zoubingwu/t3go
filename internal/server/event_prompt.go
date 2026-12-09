package server

import (
	"database/sql"
	"errors"
	"maps"
)

// A connection-local hint survives commands on the writer and expires on restart.
// Keep the stored anchor and its references atomic with the event append.
func threadEventRow(tx *sql.Tx, key, thread, command, kind, ts string, payload, meta object) (int64, error) {
	if kind == "turn-item.updated" {
		stripToolImageBytes(payload)
	}
	stored := payload
	promptKey := ""
	var anchor int64
	if kind == "subagent.updated" || kind == "turn-item.updated" && payload["type"] == "subagent" {
		promptKey = kind + ":" + rawString(payload, "id")
		if _, err := tx.Exec("CREATE TEMP TABLE IF NOT EXISTS task_prompt_hints(key TEXT PRIMARY KEY, anchor INTEGER NOT NULL, used INTEGER NOT NULL UNIQUE)"); err != nil {
			return 0, err
		}
		err := tx.QueryRow(`SELECT e.sequence FROM temp.task_prompt_hints h JOIN orchestration_events e ON h.anchor=e.sequence
			WHERE h.key=? AND json_type(e.payload_json,'$.promptSequence') IS NULL AND json_extract(e.payload_json,'$.prompt')=?`, promptKey, payload["prompt"]).Scan(&anchor)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
		if anchor != 0 {
			stored = maps.Clone(payload)
			stored["prompt"], stored["promptSequence"] = "", anchor
		}
	}
	res, err := tx.Exec(`INSERT INTO orchestration_events(event_id,aggregate_kind,stream_id,stream_version,event_type,occurred_at,command_id,correlation_id,actor_kind,payload_json,metadata_json,application_event_version)
 SELECT ?,'thread',?,COALESCE(MAX(stream_version),-1)+1,?,?,NULLIF(?,''),NULLIF(?,''),'server',?,?,2 FROM orchestration_events WHERE aggregate_kind='thread' AND stream_id=?`, key, thread, kind, ts, command, command, jsonValue(stored), jsonValue(meta), thread)
	if err != nil {
		return 0, err
	}
	seq, err := res.LastInsertId()
	if err != nil || promptKey == "" {
		return seq, err
	}
	if anchor == 0 {
		anchor = seq
	}
	if _, err = tx.Exec("INSERT OR REPLACE INTO temp.task_prompt_hints(key,anchor,used) VALUES(?,?,?)", promptKey, anchor, seq); err != nil {
		return 0, err
	}
	_, err = tx.Exec(`DELETE FROM temp.task_prompt_hints WHERE used=(SELECT MIN(used) FROM temp.task_prompt_hints) AND (SELECT count(*) FROM temp.task_prompt_hints)>4096`)
	return seq, err
}

const restoredEventPayload = `CASE WHEN event_type IN ('subagent.updated','turn-item.updated') AND json_type(payload_json,'$.promptSequence')='integer'
THEN json_set(json_remove(payload_json,'$.promptSequence'),'$.prompt',(SELECT json_extract(anchor.payload_json,'$.prompt') FROM orchestration_events anchor WHERE anchor.sequence=json_extract(orchestration_events.payload_json,'$.promptSequence')))
ELSE payload_json END`
