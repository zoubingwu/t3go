package server

import (
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
)

//go:embed upgrade-015.sql
var schema015 string

func upgradeSchema(tx *sql.Tx, head int) error {
	for _, section := range strings.Split(schema015, "-- migration ")[1:] {
		number, body, _ := strings.Cut(section, "\n")
		id, err := strconv.Atoi(number)
		if err != nil {
			return err
		}
		if id <= head {
			continue
		}
		if id == 130 {
			var hasIndex bool
			if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='orchestration_v2_message_search')").Scan(&hasIndex); err != nil {
				return err
			}
			if !hasIndex {
				continue
			}
			for _, suffix := range []string{"insert", "update", "delete", "thread_exclude", "thread_include"} {
				if _, err := tx.Exec("DROP TRIGGER IF EXISTS orchestration_v2_message_search_" + suffix); err != nil {
					return err
				}
			}
			body = messageSearchTriggers + body
		}
		if _, err := tx.Exec(body); err != nil {
			return err
		}
	}
	// Read one old payload at a time. A single tool output can hold several large images.
	for _, source := range []struct{ table, filter string }{
		{"orchestration_v2_projection_turn_items", "type='dynamic_tool'"},
		{"orchestration_events", "application_event_version=2 AND aggregate_kind='thread' AND event_type='turn-item.updated' AND json_extract(payload_json,'$.type')='dynamic_tool'"},
	} {
		var row int64
		for {
			var raw string
			err := tx.QueryRow("SELECT rowid,payload_json FROM "+source.table+" WHERE rowid>? AND instr(payload_json,'image')>0 AND json_valid(payload_json) AND "+source.filter+" ORDER BY rowid LIMIT 1", row).Scan(&row, &raw)
			if errors.Is(err, sql.ErrNoRows) {
				break
			}
			if err != nil {
				return err
			}
			var item object
			dec := json.NewDecoder(strings.NewReader(raw))
			dec.UseNumber()
			if err := dec.Decode(&item); err != nil {
				return err
			}
			if stripToolImageBytes(item) {
				if _, err := tx.Exec("UPDATE "+source.table+" SET payload_json=? WHERE rowid=?", jsonValue(item), row); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
