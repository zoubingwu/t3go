package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
)

const detailLimit = 256 * 1024

func detailValue(v any) any {
	if s, ok := v.(string); ok {
		return truncateWire(s, detailLimit)
	}
	if jsJSONBytes(v) <= detailLimit {
		return v
	}
	raw, _ := json.Marshal(v)
	s, _ := legacyJSONStringify(raw)
	return truncateWire(s, detailLimit)
}

func toolImage(v any) (object, *string) {
	m, ok := v.(object)
	if !ok || m["type"] != "image" {
		return nil, nil
	}
	mime := rawString(m, "mimeType")
	data := m["data"]
	if source, ok := m["source"].(object); ok {
		if source["type"] != "base64" {
			return nil, nil
		}
		mime = rawString(source, "media_type")
		data = source["data"]
	}
	mime = strings.ToLower(mime)
	switch mime {
	case "image/png", "image/jpeg", "image/webp", "image/gif":
	default:
		return nil, nil
	}
	marker := object{"type": "image", "mimeType": mime}
	if text, ok := data.(string); ok {
		return marker, &text
	}
	return marker, nil
}

func detailResult(v any) any {
	images := []any{}
	omit := func(block any) any {
		m, data := toolImage(block)
		if m != nil && len(images) < 8 {
			images = append(images, m)
		}
		if data != nil {
			return m
		}
		return block
	}
	blocks := func(values []any) []any {
		out := make([]any, len(values))
		for i, b := range values {
			out[i] = omit(b)
		}
		return out
	}
	switch x := v.(type) {
	case []any:
		v = blocks(x)
	case object:
		if content, ok := x["content"].([]any); ok {
			out := maps.Clone(x)
			out["content"] = blocks(content)
			v = out
		} else {
			v = omit(x)
		}
	}
	bounded := detailValue(v)
	if s, ok := bounded.(string); ok && len(images) > 0 {
		return append([]any{object{"type": "text", "text": s}}, images...)
	}
	return bounded
}

func detailOutput(v any) any {
	if m, ok := v.(object); ok {
		result, has := m["result"]
		app := appReference(m["t3McpApp"])
		if has && app != nil {
			fits := jsJSONBytes(result) <= detailLimit
			if s, ok := result.(string); ok {
				fits = len(s) <= detailLimit
			}
			if !fits {
				result = detailResult(result)
			}
			return object{"t3McpApp": app, "result": result}
		}
	}
	return detailResult(v)
}

func detailItem(item object) object {
	out := maps.Clone(item)
	capText := func(key string) {
		if s, ok := item[key].(string); ok {
			out[key] = truncateWire(s, detailLimit)
		}
	}
	switch item["type"] {
	case "command_execution":
		capText("input")
		capText("output")
	case "dynamic_tool":
		out["input"] = detailValue(item["input"])
		if v, ok := item["output"]; ok {
			out["output"] = detailOutput(v)
		}
	case "subagent":
		capText("prompt")
		capText("progress")
		capText("result")
	case "file_change":
		out = wireItem(item)
		capText("diffStr")
		if strings.Trim(rawString(item, "diffStr"), jsWhitespace) == "" {
			capText("oldStr")
			capText("newStr")
		}
	case "handoff":
		delete(out, "summary")
	}
	return out
}

type turnItemReadError struct{ thread, name, message string }

func (e *turnItemReadError) Error() string { return e.message }
func (e *turnItemReadError) failure() object {
	return object{"_tag": "Fail", "error": object{"_tag": "OrchestrationV2GetThreadProjectionError", "threadId": e.thread, "message": "Failed to load turn item",
		"cause": object{"name": "OrchestratorProjectionError", "message": "Failed to load orchestration projection for thread " + e.thread + ".",
			"cause": object{"name": "ProjectionStoreReadError", "message": "Failed to read orchestration projection for thread " + e.thread + ".", "cause": object{"name": e.name, "message": e.message}}}}}
}

func invalidItemMessage(raw []byte) string {
	var m object
	if err := json.Unmarshal(raw, &m); err != nil {
		return err.Error()
	}
	if shape, ok := itemShapes[rawString(m, "type")]; ok {
		n := storageContracts.Nodes[shape]
		for _, key := range n.Required {
			v, exists := m[key]
			if !exists {
				return fmt.Sprintf("Missing key\n  at [%q]", key)
			}
			if _, ok := decodeStoredShape(n.Fields[key], v, key); !ok {
				return fmt.Sprintf("Expected %s\n  at [%q]", strings.ToLower(storageContracts.Nodes[n.Fields[key]].Type), key)
			}
		}
	}
	var types []string
	for _, id := range storageContracts.Nodes[storageContracts.Roots["OrchestrationV2TurnItemJson"]].Members {
		kind := storageContracts.Nodes[storageContracts.Nodes[id].Fields["type"]].Value
		types = append(types, fmt.Sprintf(`{ readonly "type": %q, ... }`, kind))
	}
	return "Expected " + strings.Join(types, " | ")
}

func (s *Server) turnItem(payload object) (object, error) {
	fields := map[string]string{}
	for _, key := range []string{"threadId", "itemId"} {
		v, ok := payload[key]
		if !ok {
			return nil, fmt.Errorf("Missing key\n  at [%q]", key)
		}
		id, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("Expected string\n  at [%q]", key)
		}
		id = strings.Trim(id, jsWhitespace)
		if id == "" {
			return nil, fmt.Errorf("Expected a non-blank string\n  at [%q]", key)
		}
		fields[key] = id
	}
	if v, ok := payload["revision"]; ok && v != nil {
		if _, ok := v.(string); !ok {
			return nil, errors.New("Expected string | null\n  at [\"revision\"]")
		}
	}
	if err := s.ensureLegacyTranscript(fields["threadId"]); err != nil {
		return nil, err
	}
	m, err := s.storedTurnItem(fields["threadId"], fields["itemId"])
	if err != nil || m == nil {
		return object{"item": nil}, err
	}
	return object{"item": detailItem(m)}, nil
}

func (s *Server) storedTurnItem(thread, item string) (object, error) {
	var raw []byte
	err := s.exportReaders.QueryRow("SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND turn_item_id=?", thread, item).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	m, _ := decodeStoredJSON("OrchestrationV2TurnItemJson", raw).(object)
	if m == nil {
		return nil, &turnItemReadError{thread, "SchemaError", invalidItemMessage(raw)}
	}
	return m, nil
}
