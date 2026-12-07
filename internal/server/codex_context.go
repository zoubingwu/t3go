package server

import (
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"sync"
)

type codexContextEntry struct {
	Kind  string `json:"kind"`
	Value string `json:"value"`
}

type codexContextEntries map[string]codexContextEntry

type codexAppNote struct {
	key, text string
}

func (n codexAppNote) entry() codexContextEntry {
	return codexContextEntry{Kind: "untrusted", Value: n.text}
}

var codexAppContextKey = regexp.MustCompile(`[^\w.-]`)

// Read notes already stored by the T3 client. A fresh, non-scheduled turn
// clears earlier notes, and later source rollbacks do not affect a fork.
func (s *Server) codexAppNotes(q queryer, thread string) []codexAppNote {
	rows, err := q.Query(`WITH boundary AS (
	 SELECT COALESCE(MAX(b.ordinal), 0) AS min_ordinal
	 FROM orchestration_v2_projection_runs b
	 WHERE b.thread_id=?1 AND json_extract(b.payload_json,'$.freshContext')=1
	   AND b.status <> 'queued'
	   AND NOT (b.status='cancelled'
	     AND json_extract(b.payload_json,'$.startedAt') IS NULL
	     AND json_extract(b.payload_json,'$.restartContinuationOfRunId') IS NULL)
	   AND (SELECT json_extract(ti.payload_json,'$.scheduledTaskId')
	     FROM orchestration_v2_projection_turn_items ti
	     WHERE ti.thread_id=b.thread_id AND ti.type='user_message'
	       AND (ti.run_id=b.run_id OR json_extract(ti.payload_json,'$.messageId')=json_extract(b.payload_json,'$.userMessageId'))
	     ORDER BY ti.run_id=b.run_id DESC, ti.ordinal LIMIT 1) IS NULL
	)
	SELECT note.item_id, note.text FROM mcp_app_model_context note
	CROSS JOIN boundary
	JOIN orchestration_v2_projection_turn_items item ON item.turn_item_id=note.item_id
	LEFT JOIN orchestration_v2_projection_runs run ON run.run_id=item.run_id
	WHERE note.thread_id=?1 AND (run.status IS NULL OR run.status <> 'rolled_back' OR run.thread_id <> note.thread_id)
	  AND (boundary.min_ordinal=0 OR (run.thread_id=note.thread_id AND run.ordinal>=boundary.min_ordinal))
	ORDER BY note.updated_at, note.item_id`, thread)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Could not read Codex app context.")
		return nil
	}
	defer rows.Close()
	var notes []codexAppNote
	for rows.Next() {
		var id, text string
		if err := rows.Scan(&id, &text); err != nil {
			fmt.Fprintln(os.Stderr, "Could not read Codex app context.")
			return nil
		}
		notes = append(notes, codexAppNote{key: "mcp_app_" + codexAppContextKey.ReplaceAllString(id, "_"), text: text})
	}
	if rows.Err() != nil {
		fmt.Fprintln(os.Stderr, "Could not read Codex app context.")
		return nil
	}
	return notes
}

func codexContextText(key string, entry codexContextEntry) string {
	if entry.Kind == "untrusted" {
		key = "external_" + key
	}
	return "<" + key + ">" + entry.Value + "</" + key + ">"
}

type codexTurnContext struct {
	mu   sync.Mutex
	sent codexContextEntries
	keys []string
}

func newCodexTurnContext(entries codexContextEntries, notes []codexAppNote) *codexTurnContext {
	c := &codexTurnContext{sent: entries, keys: slices.Sorted(maps.Keys(entries))}
	c.acknowledge(notes)
	return c
}

func (c *codexTurnContext) unsent(notes []codexAppNote) []codexAppNote {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.DeleteFunc(notes, func(n codexAppNote) bool { return c.sent[n.key] == n.entry() })
}

func (c *codexTurnContext) acknowledge(notes []codexAppNote) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, note := range notes {
		if _, known := c.sent[note.key]; !known {
			c.keys = append(c.keys, note.key)
		}
		c.sent[note.key] = note.entry()
	}
}

func (c *codexTurnContext) restoreItems() []object {
	c.mu.Lock()
	defer c.mu.Unlock()
	items := make([]object, 0, len(c.sent))
	for _, key := range c.keys {
		entry := c.sent[key]
		role := "developer"
		if entry.Kind == "untrusted" {
			role = "user"
		}
		content := []object{{"type": "input_text", "text": codexContextText(key, entry)}}
		items = append(items, object{"type": "message", "role": role, "content": content})
	}
	return items
}
