package server

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode/utf16"
)

var webhookTokenInText = regexp.MustCompile(`(/(?:v1/hooks/[0-9a-f]{16}|api/hooks)/[^/\s"'\\\x{00a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}\x{feff}]+/)[A-Za-z0-9_-]+`)

func mcpPretty(raw json.RawMessage) string {
	canonical, err := legacyJSONStringify(raw)
	if err != nil {
		return ""
	}
	var b bytes.Buffer
	if json.Indent(&b, []byte(canonical), "", "  ") != nil {
		return ""
	}
	return b.String()
}

func mcpDynamicInput(input json.RawMessage) json.RawMessage {
	schedule := rawObjectField(input, "schedule")
	signature := rawObjectField(schedule, "signature")
	if raw := rawObjectField(signature, "secret"); len(raw) == 0 || raw[0] != '"' {
		return input
	}
	replace := func(raw json.RawMessage, key string, v json.RawMessage) json.RawMessage {
		fields := policyFields(raw)
		for i, f := range fields {
			if f.name == key {
				fields[i].raw = v
			}
		}
		return policyObject(fields)
	}
	return replace(input, "schedule", replace(schedule, "signature", replace(signature, "secret", json.RawMessage(`"[withheld]"`))))
}

func mcpItemText(v object, raw json.RawMessage) any {
	lines := func(parts ...any) string {
		var out []string
		for _, part := range parts {
			if s, ok := part.(string); ok {
				out = append(out, s)
			}
		}
		return strings.Join(out, "\n")
	}
	first := func(keys ...string) any {
		for _, key := range keys {
			if v[key] != nil {
				return v[key]
			}
		}
		return nil
	}
	fields := func(keys ...string) string {
		list := make([]policyField, 0, len(keys))
		for _, k := range keys {
			if value := rawObjectField(raw, k); value != nil {
				if k == "input" && v["type"] == "dynamic_tool" {
					value = mcpDynamicInput(value)
				}
				list = append(list, policyField{k, value})
			}
		}
		return mcpPretty(policyObject(list))
	}
	switch v["type"] {
	case "user_message", "assistant_message", "reasoning":
		return v["text"]
	case "notification":
		return lines(v["summary"], v["detail"])
	case "proposed_plan":
		return v["markdown"]
	case "todo_list":
		parts := []any{v["explanation"]}
		for _, e := range arrayField(v, "steps") {
			step := asObject(e)
			parts = append(parts, "["+rawString(step, "status")+"] "+rawString(step, "text"))
		}
		return lines(parts...)
	case "user_input_request":
		return mcpPretty(rawObjectField(raw, "questions"))
	case "file_change":
		var changes any
		if v["additions"] != nil || v["deletions"] != nil {
			added, _ := v["additions"].(float64)
			removed, _ := v["deletions"].(float64)
			changes = fmt.Sprintf("+%.0f -%.0f", added, removed)
		}
		return lines(v["fileName"], changes, first("diffStr", "newStr"))
	case "command_execution":
		return lines("$ "+rawString(v, "input"), v["output"])
	case "file_search":
		return fields("pattern", "results")
	case "web_search":
		return fields("patterns", "results")
	case "approval_request":
		return lines(first("prompt", "requestKind"), v["reason"])
	case "checkpoint":
		return mcpPretty(rawObjectField(raw, "files"))
	case "run_interrupt_request", "run_interrupt_result", "system_notice":
		return v["message"]
	case "error":
		return asObject(v["failure"])["message"]
	case "compaction":
		return v["summary"]
	case "handoff":
		if v["summary"] != nil {
			return v["summary"]
		}
		return fmt.Sprintf("%v handoff to %v", v["strategy"], v["toProviderInstanceId"])
	case "fork":
		return fmt.Sprintf("Forked to thread %v.", v["targetThreadId"])
	case "thread_created":
		return fmt.Sprintf("Created thread %v with %v (%v).", v["targetThreadId"], v["targetProviderInstanceId"], v["targetModel"])
	case "secret_request":
		return fmt.Sprintf("Asked the user for %v: %v.", v["label"], v["secretStatus"])
	case "feedback_request":
		preview := asObject(v["preview"])
		return fmt.Sprintf("Asked the user to approve a %v report about %v for the T3 team: %v.", preview["kind"], preview["subject"], v["feedbackStatus"])
	case "link_request":
		target := v["url"]
		if target == nil {
			target = "an environment"
		}
		if v["linkStatus"] == "linked" {
			if v["linkedLabel"] != nil {
				target = v["linkedLabel"]
			}
			return fmt.Sprintf("Linked %v (%v).", target, v["linkedAccess"])
		}
		return fmt.Sprintf("Asked the user to link %v: %v.", target, v["linkStatus"])
	case "subagent":
		return first("result", "progress", "prompt")
	case "dynamic_tool":
		return fields("toolName", "input", "output")
	}
	return nil
}

type mcpTextItem struct {
	row           object
	title         any
	units         []uint16
	offset, chars int
}

func mcpTimelineEntry(tx *sql.Tx, row, args object) (mcpTextItem, error) {
	v := asObject(row["item"])
	var raw, msgRaw []byte
	if row["sourceThreadId"] == v["threadId"] {
		err := tx.QueryRow(`SELECT i.payload_json,m.payload_json FROM orchestration_v2_projection_turn_items i
 LEFT JOIN orchestration_v2_projection_messages m ON i.type IN ('assistant_message','user_message')
 AND m.thread_id=i.thread_id AND m.message_id=json_extract(i.payload_json,'$.messageId')
 WHERE i.thread_id=? AND i.turn_item_id=?`, row["sourceThreadId"], row["sourceItemId"]).Scan(&raw, &msgRaw)
		if err != nil {
			return mcpTextItem{}, err
		}
		v, _ = decodeStoredJSON("OrchestrationV2TurnItemJson", raw).(object)
		if v == nil {
			return mcpTextItem{}, mcpReadFailure(rawString(row, "sourceThreadId"))
		}
	}
	var msg object
	if msgRaw != nil {
		msg, _ = decodeStoredJSON("OrchestrationV2ConversationMessageJson", msgRaw).(object)
		if msg == nil {
			return mcpTextItem{}, mcpReadFailure(rawString(row, "sourceThreadId"))
		}
	}
	actor := msg["createdBy"]
	if msg["role"] == "user" && strings.EqualFold(strings.Trim(rawString(msg, "text"), jsWhitespace), "/compact") && len(arrayField(msg, "attachments")) == 0 && (msg["idleCompaction"] != nil || actor == "agent" && msg["creationSource"] == "server") {
		actor = "system"
	}
	r := object{"position": row["position"], "visibility": row["visibility"], "sourceThreadId": row["sourceThreadId"], "itemId": row["sourceItemId"], "runId": v["runId"], "messageId": nil, "createdBy": actor, "creationSource": msg["creationSource"], "type": v["type"], "status": v["status"], "updatedAt": legacyDate(v["updatedAt"], rawString(v, "updatedAt"))}
	if v["type"] == "user_message" || v["type"] == "assistant_message" {
		r["messageId"] = v["messageId"]
	}
	if v["type"] == "subagent" {
		r["subagentId"] = v["subagentId"]
	}
	if msg["senderThreadId"] != nil {
		r["senderThreadId"] = msg["senderThreadId"]
	}
	entry := mcpTextItem{row: r, title: v["title"], chars: mcpInt(args, "maxCharsPerItem", 500, 20000)}
	if text, ok := mcpItemText(v, raw).(string); ok {
		entry.units = unitsOf(webhookTokenInText.ReplaceAllString(text, "${1}[withheld]"))
		if args["itemId"] != nil {
			entry.offset = mcpInt(args, "textOffset", 0, len(entry.units))
		}
	}
	return entry, nil
}

func mcpEnd(units []uint16, start, count int) int {
	end := min(len(units), start+count)
	if end > start && end < len(units) && units[end-1] >= 0xd800 && units[end-1] <= 0xdbff {
		if end-1 > start {
			return end - 1
		}
		return end + 1
	}
	return end
}

func (e mcpTextItem) render(chars int, title any) json.RawMessage {
	row := e.row
	row["title"], row["text"], row["textTruncated"], row["nextTextOffset"] = title, nil, false, nil
	if e.units != nil {
		end := mcpEnd(e.units, e.offset, chars)
		part := e.units[e.offset:end]
		if len(part) > 0 && part[0] >= 0xdc00 && part[0] <= 0xdfff {
			// A caller-supplied offset may start on the second half of an emoji.
			row["text"] = json.RawMessage(fmt.Sprintf(`"\u%04x`, part[0]) + jsJSON(string(utf16.Decode(part[1:])))[1:])
		} else {
			row["text"] = string(utf16.Decode(part))
		}
		if end < len(e.units) {
			row["textTruncated"], row["nextTextOffset"] = true, end
		}
	}
	return json.RawMessage(orderedIdentityJSON(row, strings.Fields("position visibility sourceThreadId itemId subagentId runId messageId createdBy creationSource senderThreadId type status title text textTruncated nextTextOffset updatedAt")...))
}

func (e mcpTextItem) fit(budget int) json.RawMessage {
	longest := func(title any) json.RawMessage {
		n := sort.Search(max(e.chars-2, 0), func(i int) bool { return len(e.render(i+2, title)) > budget })
		return e.render(n+1, title)
	}
	raw := longest(e.title)
	title, ok := e.title.(string)
	if !ok || len(raw) <= budget {
		return raw
	}
	units := unitsOf(title)
	cut := func(n int) string { return string(utf16.Decode(units[:mcpEnd(units, 0, n)])) }
	n := sort.Search(max(len(units)-1, 0), func(i int) bool { return len(e.render(1, cut(i+1))) > budget/2 })
	return longest(cut(n))
}
