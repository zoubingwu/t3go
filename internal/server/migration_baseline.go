package server

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
)

const importApplicationEvents = `
 INSERT INTO orchestration_events(event_id,aggregate_kind,stream_id,stream_version,event_type,occurred_at,command_id,causation_event_id,correlation_id,actor_kind,payload_json,metadata_json,application_event_version)
 SELECT e.event_id,'thread',e.thread_id,coalesce((SELECT max(stream_version)+1 FROM orchestration_events WHERE aggregate_kind='thread' AND stream_id=e.thread_id),0),
 e.event_type,e.occurred_at,e.command_id,NULL,e.command_id,iif(e.raw_event_id IS NULL,'server','provider'),e.payload_json,
 json_patch('{"applicationEventVersion":2}',json_object('runId',e.run_id,'nodeId',e.node_id,'driver',e.driver,'providerInstanceId',e.provider_instance_id,'rawEventId',e.raw_event_id)),2
 FROM orchestration_v2_events e WHERE e.sequence=? AND NOT EXISTS(SELECT 1 FROM orchestration_events WHERE event_id=e.event_id)`

const insertProjectBaseline = `
 INSERT INTO orchestration_events(event_id,aggregate_kind,stream_id,stream_version,event_type,occurred_at,command_id,causation_event_id,correlation_id,actor_kind,payload_json,metadata_json,application_event_version)
 VALUES(?1,'project',?2,coalesce((SELECT max(stream_version)+1 FROM orchestration_events WHERE aggregate_kind='project' AND stream_id=?2),0),
 ?3,?4,NULL,?6,NULL,'server',?5,'{"applicationEventVersion":2,"migration":39}',2)`

func baselineApplicationEvents(tx *sql.Tx, script string) error {
	before, after, ok := strings.Cut(script, "-- baseline application events")
	if !ok {
		return errors.New("missing application event baseline")
	}
	if _, err := tx.Exec(before); err != nil {
		return err
	}
	if err := copyHistoricalEvents(tx); err != nil {
		return err
	}
	if err := baselineProjects(tx); err != nil {
		return err
	}
	_, err := tx.Exec(after)
	return err
}

func copyHistoricalEvents(tx *sql.Tx) error {
	rows, err := tx.Query("SELECT sequence FROM orchestration_v2_events ORDER BY sequence")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var seq int64
		if err := rows.Scan(&seq); err != nil {
			return err
		}
		if _, err := tx.Exec(importApplicationEvents, seq); err != nil {
			return err
		}
	}
	return rows.Err()
}

func baselineProjects(tx *sql.Tx) error {
	rows, err := tx.Query(`SELECT project_id,title,workspace_root,default_model_selection_json,scripts_json,created_at,updated_at,deleted_at FROM projection_projects ORDER BY created_at,project_id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var p struct {
			ID      string          `json:"projectId"`
			Title   string          `json:"title"`
			Root    string          `json:"workspaceRoot"`
			Model   json.RawMessage `json:"defaultModelSelection"`
			Scripts json.RawMessage `json:"scripts"`
			Created string          `json:"createdAt"`
			Updated string          `json:"updatedAt"`
		}
		var model, deleted sql.NullString
		var scripts string
		if err := rows.Scan(&p.ID, &p.Title, &p.Root, &model, &scripts, &p.Created, &p.Updated, &deleted); err != nil {
			return err
		}
		if model.Valid {
			p.Model = json.RawMessage(model.String)
		}
		p.Scripts = json.RawMessage(scripts)
		var buf bytes.Buffer
		encoder := json.NewEncoder(&buf)
		encoder.SetEscapeHTML(false)
		if err := encoder.Encode(p); err != nil {
			return err
		}
		createdJSON, err := legacyJSONStringify(buf.Bytes())
		if err != nil {
			return err
		}
		prefix := "migration:39:project:" + p.ID + ":"
		if _, err := tx.Exec(insertProjectBaseline, prefix+"baseline", p.ID, "project.created", p.Updated, createdJSON, nil); err != nil {
			return err
		}
		if deleted.Valid {
			buf.Reset()
			d := struct {
				ID string `json:"projectId"`
				At string `json:"deletedAt"`
			}{p.ID, deleted.String}
			if err := encoder.Encode(d); err != nil {
				return err
			}
			deletedJSON, err := legacyJSONStringify(buf.Bytes())
			if err != nil {
				return err
			}
			if _, err := tx.Exec(insertProjectBaseline, prefix+"deleted", p.ID, "project.deleted", deleted.String, deletedJSON, prefix+"baseline"); err != nil {
				return err
			}
		}
	}
	return rows.Err()
}
