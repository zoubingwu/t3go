package server

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
)

// List and read share the Project schema for a page item and a single row.
//
//go:embed mcp_project_tools.json
var mcpProjectSchemas []byte

var mcpProjectTools = sync.OnceValue(func() []object {
	var tools []object
	if err := json.Unmarshal(mcpProjectSchemas, &tools); err != nil {
		panic(err)
	}
	listSchema := asObject(tools[0]["outputSchema"])
	asObject(asObject(listSchema["properties"])["projects"])["items"] = tools[1]["outputSchema"]
	for _, tool := range tools {
		if tool["outputSchema"] == nil {
			tool["outputSchema"] = tools[1]["outputSchema"]
		}
	}
	return tools
})

func mcpToolFailure(code, message string) object {
	f := object{"_tag": "OrchestratorMcpFailure", "code": code, "message": message}
	return object{"isError": true, "content": []object{{"type": "text", "text": orderedIdentityJSON(f, "_tag", "code", "message")}}}
}

func mcpToolResult(raw string) object {
	return object{"isError": false, "structuredContent": json.RawMessage(raw), "content": []object{{"type": "text", "text": raw}}}
}

func mcpProjectFields(p object) string {
	for key, fields := range map[string][]string{
		"scripts":        strings.Fields("id name command icon runOnWorktreeCreate runOnSettle stopOnSettle async previewUrl autoOpenPreview"),
		"trackedFolders": strings.Fields("path name discovered"),
	} {
		arr := arrayField(p, key)
		rows := make([]json.RawMessage, 0, len(arr))
		for _, item := range arr {
			rows = append(rows, json.RawMessage(orderedIdentityJSON(asObject(item), fields...)))
		}
		p[key] = rows
	}
	for key, fields := range map[string][]string{
		"repositoryIdentity":    strings.Fields("canonicalKey locator rootPath displayName provider owner name origin"),
		"projectIcon":           strings.Fields("kind emoji name text color"),
		"defaultModelSelection": strings.Fields("provider instanceId model options"),
	} {
		if value := asObject(p[key]); value != nil {
			p[key] = json.RawMessage(orderedIdentityJSON(value, fields...))
		}
	}
	return orderedIdentityJSON(p, strings.Fields("id title workspaceRoot repositoryIdentity faviconPath projectIcon defaultModelSelection defaultThreadEnvMode autoPull scripts trackedFolders pinnedAt archivedAt createdAt updatedAt deletedAt commitError")...)
}

func (s *Server) mcpProjectRow(ctx context.Context, settings, p object, resolve bool) string {
	root := rawString(p, "workspaceRoot")
	if resolve {
		p["repositoryIdentity"] = s.projectPageIdentity(ctx, root)
	} else {
		s.enrichProject(p)
	}
	if p["faviconPath"] == nil {
		if path, _ := s.faviconPath(root, ""); path != "" {
			p["faviconPath"] = path
		}
	}
	s.scheduleFolderSync(p)
	if icon := asObject(p["projectIcon"]); icon != nil && icon["kind"] == "lucide" {
		text := rawString(icon, "monogramText")
		if text == "" {
			text = rawString(icon, "monogram")
		}
		if text != "" {
			p["projectIcon"] = object{"kind": "monogram", "text": text, "color": icon["color"]}
		}
	}
	return mcpSavedProjectRow(settings, p)
}

func mcpSavedProjectRow(settings, p object) string {
	p["scripts"] = effectiveProjectScripts(settings, p)
	if settings["projectSettingsFolded"] == true {
		p["defaultModelSelection"] = nil
	}
	id := rawString(p, "id")
	if model, ok := asObject(asObject(settings[projectOverrides])[id])["defaultModelSelection"]; ok {
		p["defaultModelSelection"] = model
	}
	if model := asObject(p["defaultModelSelection"]); model != nil && !mcpProjectModelVisible(settings, id, model) {
		p["defaultModelSelection"] = nil
	}
	return mcpProjectFields(p)
}

func mcpProjectModelVisible(settings object, project string, model object) bool {
	instance, name := rawString(model, "instanceId"), rawString(model, "model")
	if !projectProviderEnabled(settings, project, instance) {
		return false
	}
	prefs := asObject(asObject(settings["providerModelPreferences"])[instance])
	if !slices.Contains(arrayField(prefs, "hiddenModels"), any(name)) {
		return true
	}
	config := asObject(asObject(asObject(settings["providerInstances"])[instance])["config"])
	return slices.ContainsFunc(arrayField(config, "customModels"), func(entry any) bool {
		if slug, ok := entry.(string); ok {
			return strings.TrimSpace(slug) == name
		}
		return str(asObject(entry), "slug") == name
	})
}

func mcpToolArguments(name string, args object, body []byte) string {
	keys := []string{"environmentId", "cursor", "limit"}
	required := ""
	switch name {
	case "tool_search":
		required = "query"
		keys = []string{required}
	case "request_secret":
		keys = strings.Fields("label reason url placeholder delivery fields value timeoutMs clientRequestId")
	case "preview_evaluate":
		required = "expression"
		keys = strings.Fields("tabId expression awaitPromise")
	case "preview_dialog":
		required = "accept"
		keys = strings.Fields("tabId accept promptText")
	case "preview_resize":
		required = "mode"
		keys = strings.Fields("tabId mode width height preset orientation timeoutMs")
	case "preview_set_appearance":
		required = "colorScheme"
		keys = strings.Fields("tabId colorScheme")
	case "t3_workflow":
		keys = workflowFields
	case "t3_environment_links", "t3_worktree_status":
		keys = nil
	case "t3_environment_link":
		keys = strings.Fields("environmentId url hint reason requestedAccess clientRequestId")
	case "t3_environment_unlink":
		required = "environmentId"
		keys = []string{required}
	case "t3_queue":
		required = "action"
		keys = strings.Fields("action environmentId threadId queuedRunId text beforeRunId targetRunId cursor limit")
	case "t3_thread_read":
		required = "threadId"
		keys = strings.Fields("environmentId threadId itemId textOffset view afterPosition beforePosition limit runLimit maxCharsPerItem")
	case "t3_thread_send":
		required = "threadId"
		keys = strings.Fields("environmentId threadId message mode freshContext outputSchema clientRequestId")
	case "t3_thread_list":
		keys = strings.Fields("environmentId projectId allProjects statuses titleContains settled snoozed includeSubagents cursor limit")
	case "t3_project_clone":
		required = "destinationPath"
		keys = strings.Fields("environmentId provider repository remoteUrl destinationPath protocol")
	case "t3_project_read":
		required = "projectId"
		keys = []string{"environmentId", required}
	case "link_pull_request", "unlink_pull_request":
		keys = strings.Fields("environmentId threadId url repository number host")
	case "link_pull_requests":
		required = "urls"
		keys = strings.Fields("environmentId threadId urls")
	case "unlink_pull_requests":
		required = "states"
		keys = strings.Fields("environmentId threadId states")
	case "list_thread_pull_requests":
		keys = strings.Fields("environmentId threadId states cursor")
	case "pull_request_create":
		required = "title"
		keys = strings.Fields("environmentId title body base draft private")
	case "pull_request_read":
		keys = strings.Fields("environmentId number repository include includeResolved cursor")
	case "pull_request_list":
		keys = strings.Fields("environmentId state involvement query limit cursor")
	case "pull_request_review":
		required = "verdict"
		keys = strings.Fields("environmentId number repository verdict expectedHeadSha body comments")
	case "pull_request_respond":
		keys = strings.Fields("environmentId number repository reviewThreadId body resolved")
	case "pull_request_update":
		keys = strings.Fields("environmentId number repository title body ready state addLabels removeLabels requestReviewers")
	case "pull_request_merge":
		required = "expectedHeadSha"
		keys = []string{"environmentId", "number", "repository", required, "method", "auto", "stack"}
	}
	shape, projectMutation := storageContracts.Roots["mcp-input:"+name]
	if projectMutation {
		keys = storageContracts.Nodes[shape].Order
	}
	var unknown []string
	for k := range args {
		if !slices.Contains(keys, k) {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) > 0 {
		if len(unknown) > 1 {
			raw := rawObjectField(rawObjectField(body, "params"), "arguments")
			canonical, _ := legacyJSONStringify(raw)
			unknown = unknown[:0]
			for _, field := range policyFields([]byte(canonical)) {
				if !slices.Contains(keys, field.name) {
					unknown = append(unknown, field.name)
				}
			}
		}
		label, more := "argument", ""
		if len(unknown) > 1 {
			label = "arguments"
		}
		if len(unknown) > 5 {
			more = fmt.Sprintf(" and %d more", len(unknown)-5)
			unknown = unknown[:5]
		}
		for i, key := range unknown {
			if cut := utf16Prefix(key, 64); cut != key {
				key = cut + "…"
			}
			unknown[i] = jsJSON(key)
		}
		accepted := strings.Join(keys, ", ")
		if accepted == "" {
			accepted = "none"
		}
		return "Unknown " + label + " " + strings.Join(unknown, ", ") + more + ". Accepted arguments: " + accepted + "."
	}
	switch name {
	case "request_secret":
		return ""
	case "preview_dialog", "preview_resize", "preview_set_appearance", "preview_evaluate":
		if _, ok := args[required]; !ok {
			return "Missing key\n  at [" + jsJSON(required) + "]"
		}
		if id := args["tabId"]; id != nil {
			tabID, ok := id.(string)
			if !ok || tabID == "" || jsLength(tabID) > 128 || strings.Trim(tabID, jsWhitespace) != tabID {
				return "Expected a trimmed tab ID of 1 to 128 characters."
			}
		}
		if timeout := args["timeoutMs"]; timeout != nil {
			ms, ok := timeout.(float64)
			if !ok || ms < 1 || ms > 60_000 || float64(int(ms)) != ms {
				return "timeoutMs must be an integer between 1 and 60000."
			}
		}
		return ""
	}
	if name == "t3_workflow" {
		return validateWorkflowArgs(args)
	}
	if name == "t3_theme_set" {
		theme := asObject(args["theme"])
		variants := asObject(theme["variants"])
		for _, roles := range []any{theme["colors"], variants["light"], variants["dark"]} {
			maps.DeleteFunc(asObject(roles), func(k string, _ any) bool { return !themeRole.MatchString(k) })
		}
	}
	if projectMutation {
		if invalid := decodeMcpProjectArguments(shape, args, body); invalid != "" {
			return invalid
		}
		if name == "t3_thread_update" && (args["action"] == "rename") != (args["title"] != nil) {
			return "rename requires title; regenerate_title does not accept one."
		}
		return ""
	}
	var issues []string
	for _, k := range keys {
		value, ok := args[k]
		message := ""
		needed := k == required || name == "pull_request_create" && k == "body" || name == "t3_thread_send" && k == "message"
		switch {
		case needed && !ok:
			message = "Missing key"
		case value == nil && !needed:
			continue
		case k == "state" || k == "involvement":
			allowed := strings.Fields("all open closed merged")
			if name == "pull_request_update" {
				allowed = []string{"open", "closed"}
			} else if k == "involvement" {
				allowed = strings.Fields("all reviewing authored")
			}
			text, isString := value.(string)
			if !slices.Contains(allowed, text) {
				message = `Expected "` + strings.Join(allowed, `" | "`) + `"`
				if !isString {
					message += " | null"
				}
			}
		case name == "tool_search" && k == "query":
			if query, ok := value.(string); !ok {
				message = "Expected string"
			} else if jsLength(query) > 500 {
				message = "Expected a value with a length of at most 500"
			}
		case k == "cursor" && name == "list_thread_pull_requests":
			if _, ok := value.(string); !ok {
				message = "Expected string | null"
			}
		case k == "cursor" && name != "pull_request_list" && name != "pull_request_read" || k == "limit" || k == "number" || k == "runLimit" || k == "maxCharsPerItem" || k == "afterPosition" || k == "beforePosition" || k == "textOffset":
			minimum := 0
			switch k {
			case "limit", "number", "runLimit", "maxCharsPerItem":
				minimum = 1
			case "afterPosition":
				minimum = -1
			}
			if n, num := value.(float64); !num {
				message = "Expected number | null"
			} else if !safeInteger(n) {
				message = "Expected an integer"
			} else if name == "pull_request_list" && (n < 1 || n > 100) {
				message = "Expected a value between 1 and 100"
			} else if n < float64(minimum) {
				message = fmt.Sprintf("Expected a value greater than or equal to %d", minimum)
			}
		case k == "requestedAccess":
			v, ok := value.(string)
			if v != "read-only" && !slices.Contains(mcpRuntimeModes, v) {
				message = `Expected "read-only" | "approval-required" | "auto-accept-edits" | "auto" | "full-access"`
				if !ok {
					message += " | null"
				}
			}
		case k == "outputSchema":
			if asObject(value) == nil {
				message = "Expected object | null"
			}
		case k == "mode":
			v, ok := value.(string)
			if !slices.Contains([]string{"auto", "queue", "steer", "restart"}, v) {
				message = `Expected "auto" | "queue" | "steer" | "restart"`
				if !ok {
					message += " | null"
				}
			}
		case k == "verdict":
			if text, ok := value.(string); !ok || !slices.Contains([]string{"comment", "approve", "request-changes"}, text) {
				message = `Expected "comment" | "approve" | "request-changes"`
			}
		case k == "comments":
			normalized, failures := mcpReviewCommentArgs(value)
			issues = append(issues, failures...)
			if len(failures) == 0 {
				args[k] = normalized
			}
		case k == "body" && name != "pull_request_respond":
			if _, ok := value.(string); !ok {
				message = "Expected string | null"
				if needed {
					message = "Expected string"
				}
			}
		case k == "addLabels" || k == "removeLabels" || k == "requestReviewers":
			issues = append(issues, mcpUpdateNameIssues(k, value)...)
		case k == "include":
			issues = append(issues, mcpPullEnumIssues(k, value, mcpReadSections)...)
		case k == "urls" || k == "states" && needed:
			if list, ok := value.([]any); !ok {
				message = "Expected array"
			} else if len(list) == 0 {
				message = "Expected a value with a length of at least 1"
			} else if k == "urls" {
				issues = append(issues, mcpStringListIssues(k, list)...)
			} else {
				issues = append(issues, mcpPullEnumIssues(k, value, []string{"open", "closed", "merged"})...)
			}
		case k == "states":
			issues = append(issues, mcpPullEnumIssues(k, value, []string{"open", "closed", "merged"})...)
		case k == "statuses":
			issues = append(issues, mcpStatusIssues(value)...)
		case k == "draft" || k == "private" || k == "resolved" || k == "ready" || k == "includeResolved" || k == "freshContext" || k == "allProjects" || k == "settled" || k == "snoozed" || k == "includeSubagents" || k == "auto" || k == "stack":
			if _, ok := value.(bool); !ok {
				message = "Expected boolean | null"
			}
		case k == "action":
			v, _ := value.(string)
			if !slices.Contains(strings.Fields("list read edit cancel reorder promote_to_steer"), v) {
				message = `Expected "list" | "read" | "edit" | "cancel" | "reorder" | "promote_to_steer"`
			}
		case k == "text":
			if v, ok := value.(string); !ok {
				message = "Expected string | null"
			} else if jsLength(v) > 100000 {
				message = "Expected a value with a length of at most 100000"
			}
		case k == "view":
			if v, ok := value.(string); !ok {
				message = `Expected "messages" | "activity" | null`
			} else if v != "messages" && v != "activity" {
				message = `Expected "messages" | "activity"`
			}
		case k == "protocol":
			v, ok := value.(string)
			if !slices.Contains([]string{"auto", "ssh", "https"}, v) {
				message = `Expected "auto" | "ssh" | "https"`
				if !ok {
					message += " | null"
				}
			}
		case k == "method":
			v, ok := value.(string)
			if !slices.Contains([]string{"merge", "squash", "rebase", "fast-forward"}, v) {
				message = `Expected "merge" | "squash" | "rebase" | "fast-forward"`
				if !ok {
					message += " | null"
				}
			}
		default:
			if text, ok := value.(string); !ok {
				message = "Expected string"
				if !needed {
					message += " | null"
				}
			} else if strings.Trim(text, jsWhitespace) == "" {
				message = "Expected a non-blank string"
			} else {
				n := jsLength(strings.Trim(text, jsWhitespace))
				switch {
				case k == "provider" && n > 64:
					message = "Expected a value with a length of at most 64"
				case k == "provider" && !sourceProviderKind.MatchString(strings.Trim(text, jsWhitespace)):
					message = "Expected a string matching the RegExp ^[a-z][a-z0-9-]*$"
				case k == "query" && n > 200:
					message = "Expected a value with a length of at most 200"
				case (k == "titleContains" || k == "clientRequestId") && n > 256:
					message = "Expected a value with a length of at most 256"
				case k == "clientRequestId" && strings.ContainsRune(text, '\ufffd') && mcpUnpairedKey(rawObjectField(rawObjectField(rawObjectField(body, "params"), "arguments"), k)):
					message = "clientRequestId must contain valid paired Unicode surrogates."
				case k == "message" && n > 120000:
					message = "Expected a value with a length of at most 120000"
				}
			}
		}
		if message != "" {
			issues = append(issues, message+"\n  at ["+jsJSON(k)+"]")
		}
	}
	return strings.Join(issues, "\n")
}

func (s *Server) mcpReadCall(ctx context.Context, caller mcpCaller, name string, args object) (object, string) {
	unavailable := func() (object, string) {
		return mcpToolFailure("orchestration_error", "The operation could not be completed."), ""
	}
	settings, err := s.runtimeSettings()
	if err != nil {
		return unavailable()
	}
	if name == "t3_thread_read" {
		page, err := s.mcpThreadRead(ctx, caller, args, settings)
		if err != nil {
			return mcpQueueError(err), ""
		}
		return page, ""
	}
	if name == "t3_thread_list" {
		page, err := s.mcpThreadList(ctx, caller, args)
		if err != nil {
			return mcpQueueError(err), ""
		}
		return page, ""
	}
	if name == "t3_project_read" {
		p, err := projectFrom(s.db, str(args, "projectId"))
		if errors.Is(err, sql.ErrNoRows) || (err == nil && p["deletedAt"] != nil) {
			return mcpToolFailure("invalid_request", "The project was not found."), ""
		}
		if err != nil {
			return unavailable()
		}
		return mcpToolResult(s.mcpProjectRow(ctx, settings, p, false)), ""
	}
	projects, err := projectRows(s.db, false)
	if err != nil {
		return unavailable()
	}
	start, limit := 0, 20
	if n, ok := args["cursor"].(float64); ok {
		start = int(min(n, float64(len(projects))))
	}
	if n, ok := args["limit"].(float64); ok {
		limit = int(min(n, 100))
	}
	end := min(start+limit, len(projects))
	var rows []string
	for _, p := range projects[start:end] {
		rows = append(rows, s.mcpProjectRow(ctx, settings, p, true))
	}
	cursor := "null"
	if end < len(projects) {
		cursor = fmt.Sprint(end)
	}
	return mcpToolResult(`{"projects":[` + strings.Join(rows, ",") + `],"nextCursor":` + cursor + "}"), ""
}
