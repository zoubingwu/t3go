package server

import (
	"cmp"
	"context"
	"strings"

	"t3go/internal/codex"
)

func (t *turn) acpFullAccess() bool {
	return t.s.policy.clampMode(rawString(t.thread, "runtimeMode")) == "full-access"
}

func acpChangedFile(update object) string {
	for _, loc := range arrayField(update, "locations") {
		if p := rawString(asObject(loc), "path"); p != "" {
			return p
		}
	}
	for _, v := range arrayField(update, "content") {
		part := asObject(v)
		if part["type"] == "diff" {
			if p := rawString(part, "path"); p != "" {
				return p
			}
		}
	}
	return rawString(asObject(update["rawInput"]), "path")
}

// ACP updates may carry only the new status or content for an existing tool.
func (t *turn) acpTool(session string, tools map[string]object, update object) error {
	id := rawString(update, "toolCallId")
	if id == "" {
		return nil
	}
	tool := tools[id]
	if tool == nil {
		tool = object{}
		tools[id] = tool
	}
	for _, field := range []string{"kind", "title", "status"} {
		if value := rawString(update, field); value != "" {
			tool[field] = value
		}
	}
	if v, ok := update["rawInput"]; ok {
		tool["rawInput"] = v
	}
	if path := acpChangedFile(update); path != "" {
		tool["fileName"] = path
	}
	status := rawString(tool, "status")
	switch status {
	case "pending", "completed", "failed":
	case "requires_action", "requiresAction":
		status = "waiting"
	default:
		status = "running"
	}
	var details object
	switch tool["kind"] {
	case "edit", "delete", "move":
		details = object{"type": "file_change", "title": "Changed files", "fileName": cmp.Or(rawString(tool, "fileName"), rawString(tool, "title"))}
	case "execute":
		details = object{"type": "command_execution", "input": cmp.Or(rawString(asObject(tool["rawInput"]), "command"), rawString(tool, "title"), "Command")}
	default:
		details = object{"type": "dynamic_tool", "toolName": cmp.Or(rawString(tool, "title"), rawString(tool, "kind"), "Tool"), "input": tool["rawInput"]}
	}
	key := "provider-instance:" + rawString(t.selection, "instanceId") + ":" + session + ":tool:" + id
	return t.projectNativeTool(key, id, status, details, "")
}

func (t *turn) acpApproval(ctx context.Context, cli *codex.Client, f codex.Frame, tools map[string]object) error {
	call := asObject(f.Params["toolCall"])
	native := rawString(call, "toolCallId")
	options := map[string]string{}
	for _, v := range arrayField(f.Params, "options") {
		o := asObject(v)
		kind, id := rawString(o, "kind"), rawString(o, "optionId")
		if t.driver == "grok" && kind == "allow_always" && id != "allow-edits-session" {
			continue
		}
		if options[kind] == "" && strings.TrimSpace(id) != "" {
			options[kind] = id
		}
	}
	respond := func(id string) error {
		outcome := object{"outcome": "cancelled"}
		if id != "" {
			outcome = object{"outcome": "selected", "optionId": id}
		}
		return cli.Reply(f, object{"outcome": outcome})
	}
	if native == "" {
		return respond("")
	}
	knownKind := cmp.Or(rawString(call, "kind"), rawString(tools[native], "kind"))
	read := knownKind == "read" || knownKind == "search" || knownKind == "think"
	if (t.driver == "fx" || t.driver == "grok" || t.driver == "antigravity") && t.s.policy.clampMode(rawString(t.thread, "runtimeMode")) == "auto" {
		read = false
	}
	autoEdit := t.driver == "antigravity" && t.s.policy.clampMode(rawString(t.thread, "runtimeMode")) == "auto-accept-edits" && (knownKind == "edit" || knownKind == "move" || knownKind == "delete")
	if options["allow_once"] != "" && (read || autoEdit || t.acpFullAccess()) {
		return respond(options["allow_once"])
	}
	kind := "command"
	requestKind := knownKind
	if t.driver == "kiro" {
		requestKind = rawString(call, "kind")
	}
	switch requestKind {
	case "edit", "delete", "move":
		kind = "file-change"
	case "read", "search", "fetch":
		kind = "file-read"
	}
	prompt := cmp.Or(rawString(asObject(call["rawInput"]), "command"), rawString(call, "title"), rawString(tools[native], "title"), "Session "+rawString(f.Params, "sessionId"))
	req, item, node := t.providerApprovalRecords(native, "weak", kind, prompt, t.run["rootNodeId"])
	var choices []object
	if options["allow_once"] != "" {
		choices = append(choices, object{"decision": "accept", "label": "Allow once"})
	} else if options["allow_always"] != "" {
		choices = append(choices, object{"decision": "acceptForSession", "label": "Always allow"})
	}
	if options["reject_once"] != "" {
		choices = append(choices, object{"decision": "decline", "label": "Deny"})
	}
	item["options"] = append(choices, object{"decision": "cancel", "label": "Cancel"})
	if t.driver == "grok" {
		choices = []object{{"decision": "cancel", "label": "Cancel"}}
		for _, x := range []struct{ kind, decision, label string }{
			{"reject_once", "decline", "Decline"},
			{"allow_always", "acceptForSession", "Allow all edits this session"},
			{"allow_once", "accept", "Approve"},
		} {
			if options[x.kind] != "" {
				choices = append(choices, object{"decision": x.decision, "label": x.label})
			}
		}
		item["options"] = choices
	}
	return t.awaitApproval(ctx, req, item, node, func(decision, _ string) error {
		switch decision {
		case "accept":
			return respond(options["allow_once"])
		case "acceptForSession":
			if t.driver == "grok" {
				return respond(options["allow_always"])
			}
			return respond(cmp.Or(options["allow_once"], options["allow_always"]))
		case "decline":
			return respond(options["reject_once"])
		default:
			return respond("")
		}
	})
}
