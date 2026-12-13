package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"t3go/internal/httpbody"
)

const mcpLegacy = "2025-06-18"
const mcpStateless = "2026-07-28"
const mcpMeta = "io.modelcontextprotocol/"

type mcpRPC struct {
	w  http.ResponseWriter
	id any
}

func (rpc mcpRPC) fail(status, code int, message, tag string) {
	e := object{"code": code, "message": message}
	if tag != "" {
		e["_tag"] = tag
	}
	response(rpc.w, status, object{"jsonrpc": "2.0", "id": rpc.id, "error": e})
}

func (rpc mcpRPC) unsupported(version string) {
	e := object{"code": -32022, "message": "Unsupported protocol version '" + version + "'; supported versions: " + mcpLegacy + ", " + mcpStateless, "data": object{"requested": version, "supported": []string{mcpLegacy, mcpStateless}}}
	response(rpc.w, 400, object{"jsonrpc": "2.0", "id": rpc.id, "error": e})
}

func mcpRoutingName(method string) string {
	switch method {
	case "tools/call", "prompts/get", "events/poll", "events/stream", "events/subscribe", "events/unsubscribe":
		return "name"
	case "resources/read":
		return "uri"
	}
	return ""
}

func mcpNameMatches(value, name string) bool {
	if strings.HasPrefix(value, "=?base64?") && strings.HasSuffix(value, "?=") {
		b, e := base64.StdEncoding.DecodeString(strings.TrimSuffix(strings.TrimPrefix(value, "=?base64?"), "?="))
		return e == nil && utf8.Valid(b) && string(b) == name
	}
	return strings.IndexFunc(value, func(r rune) bool { return r != '\t' && (r < ' ' || r > '~') }) < 0 && value == name
}

func (rpc mcpRPC) admitStateless(r *http.Request, params object, method string, cancel bool) bool {
	meta := asObject(params["_meta"])
	version := r.Header.Get("Mcp-Protocol-Version")
	claim, ok := meta[mcpMeta+"protocolVersion"].(string)
	mismatch := func(message string) bool { rpc.fail(400, -32020, message, ""); return false }
	if r.Header.Values("Mcp-Protocol-Version") == nil {
		return mismatch("MCP-Protocol-Version header is required")
	}
	if !cancel && !ok {
		rpc.fail(400, -32602, "Required request metadata is missing", "")
		return false
	}
	if _, present := meta[mcpMeta+"protocolVersion"]; (!cancel || present) && (!ok || claim != version) {
		return mismatch("MCP-Protocol-Version header does not match request metadata")
	}
	if !cancel && asObject(meta[mcpMeta+"clientCapabilities"]) == nil {
		rpc.fail(400, -32602, mcpMeta+"clientCapabilities request metadata is required", "")
		return false
	}
	if version != mcpStateless {
		rpc.unsupported(version)
		return false
	}
	if r.Header.Values("Mcp-Method") == nil || method != r.Header.Get("Mcp-Method") {
		return mismatch("Mcp-Method header does not match request method")
	}
	if key := mcpRoutingName(method); key != "" {
		hasHeader := r.Header.Values("Mcp-Name") != nil
		name, ok := params[key].(string)
		if (hasHeader || (method != "events/subscribe" && method != "events/unsubscribe")) && (!hasHeader || !ok || !mcpNameMatches(r.Header.Get("Mcp-Name"), name)) {
			return mismatch("Mcp-Name header does not match request parameters")
		}
	}
	return true
}

func mcpMediaStatus(r *http.Request) int {
	types := mcpMediaTypes(r.Header.Get("Content-Type"))
	if len(types) == 0 || types[0] != "application/json" {
		return 415
	}
	accepted := mcpMediaTypes(r.Header.Get("Accept"))
	if !slices.Contains(accepted, "application/json") || !slices.Contains(accepted, "text/event-stream") {
		return 406
	}
	return 0
}

func rejectMcpMedia(w http.ResponseWriter, status int) {
	message := "Content-Type must be application/json"
	if status == http.StatusNotAcceptable {
		message = "Accept header must include both application/json and text/event-stream"
	}
	mcpRPC{w: w}.fail(status, -32600, message, "")
}

func (s *Server) mcpPost(w http.ResponseWriter, r *http.Request, caller mcpCaller) {
	mediaStatus := mcpMediaStatus(r)
	notification := strings.HasPrefix(r.Header.Get("Mcp-Method"), "notifications/") && r.Header.Get("Mcp-Protocol-Version") == mcpStateless
	if mediaStatus != 0 && !notification {
		rejectMcpMedia(w, mediaStatus)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return
	}
	var input any
	parseErr := json.Unmarshal(body, &input)
	msg := asObject(input)
	id, hasID := msg["id"]
	validID := false
	switch id.(type) {
	case string, float64:
		validID = true
	default:
		id = nil
	}
	rpc := mcpRPC{w, id}
	method, isMethod := msg["method"].(string)
	isRPC := msg["jsonrpc"] == "2.0"
	ver := r.Header.Get("Mcp-Protocol-Version")
	params := asObject(msg["params"])
	_, claim := asObject(params["_meta"])[mcpMeta+"protocolVersion"]
	init := isRPC && method == "initialize" && validID
	stateless := claim || (!init && ver == mcpStateless)
	hasSession := r.Header.Values("Mcp-Session-Id") != nil
	if stateless && isRPC && !hasID && strings.HasPrefix(method, "notifications/") && method != "notifications/cancelled" && r.Header.Get("Mcp-Method") == method && ver == mcpStateless {
		w.Header().Del("T3-Link-Expires-At")
		w.WriteHeader(202)
		return
	}
	if mediaStatus != 0 {
		rejectMcpMedia(w, mediaStatus)
		return
	}
	if batch, ok := input.([]any); ok {
		if len(batch) == 0 {
			rpc.fail(400, -32600, "Invalid Request", "InvalidRequest")
		} else {
			rpc.fail(400, -32600, "JSON-RPC batches are not supported; send each message in its own POST request", "InvalidRequest")
		}
		return
	}
	unknownVersion := r.Header.Values("Mcp-Protocol-Version") != nil && ver != mcpLegacy && ver != mcpStateless
	if parseErr != nil && unknownVersion {
		rpc.unsupported(ver)
		return
	}
	var session *legacyMCPSession
	if stateless && parseErr == nil {
		if !rpc.admitStateless(r, params, method, isRPC && !hasID && method == "notifications/cancelled") {
			return
		}
	} else if hasSession && !stateless {
		v, ok := s.mcpSessions.Load(r.Header.Get("Mcp-Session-Id"))
		if !ok {
			rpc.fail(404, -32600, "Unknown or expired MCP-Session-Id; send initialize without an MCP-Session-Id header to start a new session", "")
			return
		}
		session = v.(*legacyMCPSession)
	}
	if !stateless && !init && unknownVersion {
		rpc.unsupported(ver)
		return
	}
	if parseErr != nil {
		rpc.fail(200, -32700, "Parse error", "ParseError")
		return
	}
	_, result := msg["result"]
	_, rpcErr := msg["error"]
	isResponse := isRPC && hasID && (validID || msg["id"] == nil) && result != rpcErr
	request := isRPC && isMethod && (!hasID || validID)
	if !request && !isResponse {
		rpc.fail(200, -32600, "Invalid Request", "InvalidRequest")
		return
	}
	if method == "initialize" && hasSession {
		rpc.fail(400, -32600, "initialize must not include an MCP-Session-Id header", "InvalidRequest")
		return
	}
	if method != "initialize" && !stateless && !hasSession {
		rpc.fail(400, -32600, "MCP-Session-Id header is required; send initialize to start a session", "InvalidRequest")
		return
	}
	if !stateless && hasSession && request {
		w.Header().Set("Mcp-Protocol-Version", mcpLegacy)
	}
	if isResponse && validID && session != nil {
		session.answer(r, id, asObject(msg["result"]))
	}
	if !request || !hasID {
		w.Header().Set("Content-Type", "application/json")
		httpbody.Bytes(w, 202, nil)
		return
	}
	s.mcpDispatch(rpc, r, method, params, stateless, body, caller, session)
}

func (s *Server) mcpToolAvailable(ctx context.Context, name string, caller mcpCaller) bool {
	threadID := caller.thread
	switch name {
	case "t3_thread_group":
		return s.groupsEnabled()
	case "t3_workflow", "t3_thread_force_stop":
		return threadID == ""
	case "t3_environment_links", "t3_environment_link", "t3_environment_unlink":
		return true
	case "watch_pull_request", "unwatch_pull_request":
		return s.mcpWatchVisible(ctx, threadID)
	case "orchestrator_capabilities":
		return true
	case "t3_thread_handoff":
		return threadID != ""
	case "t3_thread_import":
		return caller.Peer == 1
	case "tool_search", "t3_submit_output", "create_threads", "delegate_task", "task_status", "task_cancel", "t3_worktree_handoff", "t3_worktree_status", "request_secret":
		return threadID != ""
	case "t3_pending_request", "t3_thread_organize", "t3_thread_update", "t3_thread_configure", "t3_thread_transfer", "t3_thread_interrupt", "t3_thread_search", "t3_attachment_prepare_upload", "t3_attachment_discard", "t3_thread_send_attachments", "schedule_task", "run_scheduled_task_now", "list_scheduled_tasks", "delete_scheduled_task", "t3_theme_read", "t3_theme_set", "t3_environment_read", "t3_environment_preferences_update", "t3_mcp_servers_read", "t3_mcp_server_update", "t3_worktree_list", "t3_thread_launch", "t3_thread_wait", "t3_thread_send", "t3_thread_read", "t3_thread_list", "t3_queue", "t3_project_list", "t3_project_read", "t3_project_clone", "t3_project_create", "t3_project_update", "t3_project_delete", "list_thread_pull_requests":
		return true
	default:
		return threadID != "" && isPreviewTool(name) || mcpIssueTool(name) || isMcpPullLinkWrite(name) || mcpForgeTool(name) && s.mcpForgeVisible(ctx, threadID)
	}
}

func (s *Server) visibleMCPTools(ctx context.Context, caller mcpCaller) []object {
	thread := caller.thread
	tools := mcpThreadTools()
	if s.mcpForgeVisible(ctx, thread) {
		tools = mcpTools()
	}
	queueIndex := slices.IndexFunc(tools, func(tool object) bool { return tool["name"] == "t3_queue" })
	tools = slices.Insert(slices.Clone(tools), queueIndex, mcpLinkTools()...)
	if s.groupsEnabled() {
		at := slices.IndexFunc(tools, func(t object) bool { return t["name"] == "t3_thread_organize" })
		tools = slices.Insert(slices.Clone(tools), at+1, groupTool())
	}
	if thread == "" {
		at := slices.IndexFunc(tools, func(t object) bool { return t["name"] == "t3_queue" })
		tools = slices.Insert(slices.Clone(tools), at+1, workflowToolSchema(), forceStopTool())
	} else {
		tools = append(slices.Clone(previewTools()), tools...)
		tools = append(tools, submitOutputToolSchema(), secretRequestSchema())
		at := slices.IndexFunc(tools, func(t object) bool { return t["name"] == "t3_worktree_list" })
		tools = slices.Insert(slices.Clone(tools), at, worktreeThreadTools()...)
	}
	if s.mcpWatchVisible(ctx, thread) {
		at := slices.IndexFunc(tools, func(t object) bool { return t["name"] == "list_thread_pull_requests" })
		if at < 0 {
			at = len(tools) - 1
		}
		tools = slices.Insert(slices.Clone(tools), at+1, pullWatchTools()...)
	}
	at := slices.IndexFunc(tools, func(t object) bool { return t["name"] == "t3_queue" })
	catalog := delegationTools()
	if thread == "" {
		catalog = catalog[:1]
	}
	tools = slices.Insert(slices.Clone(tools), at, catalog...)
	tools = slices.DeleteFunc(slices.Clone(tools), func(t object) bool {
		name := rawString(t, "name")
		return (name == "t3_thread_import" || name == "t3_thread_handoff") && !s.mcpToolAvailable(ctx, name, caller)
	})
	return append(tools, mcpIssueTools()...)
}

func (s *Server) mcpDispatch(rpc mcpRPC, r *http.Request, method string, params object, stateless bool, body []byte, caller mcpCaller, session *legacyMCPSession) {
	info := object{"name": "T3 Code", "version": s.Version}
	caps := object{"logging": object{}, "completions": object{}, "tools": object{"listChanged": true}}
	result := object{}
	switch {
	case method == "initialize" && !stateless:
		if !mcpInitializeParams(params) {
			rpc.fail(200, -32602, "Invalid method parameters", "")
			return
		}
		// Legacy sampling capabilities retain their extension fields. The shared
		// capability decoder validates them after decoding the request.
		if !mcpOptionalFields[object](asObject(asObject(params["capabilities"])["sampling"]), "context", "tools") {
			rpc.fail(200, -32603, "Internal error", "")
			return
		}
		id := uuid.NewString()
		s.mcpSessions.Store(id, &legacyMCPSession{form: supportsMCPForm(asObject(params["capabilities"])), done: make(chan struct{})})
		rpc.w.Header().Set("Mcp-Session-Id", id)
		rpc.w.Header().Set("Mcp-Protocol-Version", mcpLegacy)
		result = object{"protocolVersion": mcpLegacy, "capabilities": caps, "serverInfo": info}
	case method == "server/discover" && stateless:
		caps["extensions"] = object{mcpMeta + "events": object{}}
		caps["events"] = object{}
		result = object{"supportedVersions": []string{mcpLegacy, mcpStateless}, "capabilities": caps}
	case method == "ping" && !stateless:
	case method == "resources/list":
		result["resources"] = []any{}
	case method == "resources/templates/list":
		result["resourceTemplates"] = []any{}
	case method == "prompts/list" && !stateless:
		result["prompts"] = []any{}
	case method == "tools/list":
		tools := s.visibleMCPTools(r.Context(), caller)
		if caller.namespace != "" && r.Header.Get("T3-Tool-Exposure") == "deferred" {
			tools = s.mcpExposure.list(caller.namespace, tools)
		}
		result["tools"] = mcpCatalogue(tools, stateless)
	case method == "tools/call":
		name, ok := params["name"].(string)
		if !ok {
			rpc.fail(200, -32602, "Invalid method parameters", "")
			return
		}
		if s.mcpToolAvailable(r.Context(), name, caller) {
			args := asObject(params["arguments"])
			if _, present := params["arguments"]; present && args == nil {
				rpc.fail(200, -32602, "Invalid method parameters", "")
				return
			}
			var issue string
			if invalid := mcpToolArguments(name, args, body); invalid != "" {
				issue = "Invalid parameters for tool '" + name + "': " + invalid
			} else if name == "tool_search" {
				matches := s.mcpExposure.search(caller.namespace, rawString(args, "query"), s.visibleMCPTools(r.Context(), caller))
				result = mcpToolResult(jsJSON(object{"tools": matches}))
				if !stateless && len(matches) > 0 {
					rpc.w.Header().Set("Content-Type", "text/event-stream")
					if err := writeMCPEvent(rpc.w, object{"jsonrpc": "2.0", "method": "notifications/tools/list_changed", "params": object{}}); err == nil {
						_ = writeMCPEvent(rpc.w, object{"jsonrpc": "2.0", "id": rpc.id, "result": result})
					}
					return
				}
			} else if isPreviewTool(name) {
				result = s.mcpPreview(r.Context(), caller, name, args)
			} else if name == "request_secret" {
				result = s.mcpRequestSecret(r.Context(), caller, args)
			} else if mcpIssueTool(name) {
				result = s.mcpIssue(r.Context(), caller, name, args)
			} else if name == "t3_workflow" {
				result = s.mcpWorkflow(r.Context(), caller, args, body)
			} else if name == "t3_environment_link" {
				result = s.mcpEnvironmentLink(r.Context(), caller, args)
			} else if name == "t3_environment_unlink" {
				result = s.mcpEnvironmentUnlink(r.Context(), caller, str(args, "environmentId"))
			} else if target := str(args, "environmentId"); target != "" && target != s.id {
				result = s.forwardMcpTool(r.Context(), caller, name, target, args)
			} else if name == "t3_submit_output" {
				result = s.mcpSubmitOutput(r.Context(), caller, rawString(args, "json"))
			} else if name == "create_threads" {
				result = s.mcpCreateThreads(r.Context(), caller, args)
			} else if name == "orchestrator_capabilities" || name == "delegate_task" || name == "task_status" || name == "task_cancel" {
				result = s.mcpDelegation(r.Context(), caller, name, args)
			} else if name == "run_scheduled_task_now" {
				result = s.mcpRunScheduled(r.Context(), caller, args)
			} else if name == "schedule_task" {
				result = s.mcpSaveSchedule(r.Context(), caller, args)
			} else if name == "list_scheduled_tasks" || name == "delete_scheduled_task" {
				result = s.mcpSchedule(r.Context(), caller, name, args)
			} else if name == "t3_environment_links" {
				result = s.mcpEnvironmentLinks(r.Context(), caller)
			} else if name == "t3_project_clone" {
				result = s.mcpProjectClone(r.Context(), caller, args)
			} else if isMcpProjectMutation(name) {
				result = s.mcpProjectMutation(r.Context(), caller, name, args)
			} else if name == "t3_theme_read" {
				result = s.mcpReadTheme(args)
			} else if name == "t3_theme_set" {
				result = s.mcpSetTheme(r.Context(), caller, args, rawObjectField(rawObjectField(rawObjectField(body, "params"), "arguments"), "theme"))
			} else if name == "t3_mcp_servers_read" || name == "t3_mcp_server_update" {
				result = s.mcpManageServers(r.Context(), caller, name, args)
			} else if name == "t3_environment_read" || name == "t3_environment_preferences_update" {
				result = s.mcpEnvironmentSettings(r.Context(), caller, name, args)
			} else if name == "t3_worktree_handoff" {
				result = s.mcpWorktreeHandoff(r.Context(), caller, args)
			} else if name == "t3_worktree_status" {
				result = s.mcpWorktreeStatus(r.Context(), caller)
			} else if name == "t3_worktree_list" {
				result = s.mcpWorktreeList(r.Context(), caller, args)
			} else if name == "t3_thread_import" {
				result = s.mcpImportThread(r.Context(), caller, args)
			} else if name == "t3_thread_handoff" {
				result = s.mcpProposeHandoff(r.Context(), caller, args)
			} else if name == "t3_thread_launch" {
				result = s.mcpThreadLaunch(r.Context(), caller, args)
			} else if name == "t3_pending_request" {
				result = s.mcpPendingRequest(r.Context(), caller, args)
			} else if name == "t3_thread_organize" || name == "t3_thread_group" {
				result = s.mcpThreadOrganize(r.Context(), caller, args)
			} else if name == "t3_thread_update" {
				result = s.mcpThreadUpdate(r.Context(), caller, args)
			} else if name == "t3_thread_configure" {
				result = s.mcpThreadConfigure(r.Context(), caller, args)
			} else if name == "t3_thread_transfer" {
				result = s.mcpThreadTransfer(r.Context(), caller, args)
			} else if name == "t3_thread_force_stop" {
				result = s.mcpForceStop(r.Context(), caller, args)
			} else if name == "t3_thread_interrupt" {
				result = s.mcpThreadInterrupt(r.Context(), caller, args)
			} else if name == "t3_thread_search" {
				result = s.mcpThreadSearch(r.Context(), caller, args)
			} else if name == "t3_thread_wait" {
				result = s.mcpThreadWait(r.Context(), caller, args)
			} else if name == "t3_attachment_prepare_upload" || name == "t3_attachment_discard" {
				result = s.mcpUpload(r, caller, name, args)
			} else if name == "t3_thread_send" || name == "t3_thread_send_attachments" {
				result = s.mcpThreadSend(r.Context(), caller, args)
			} else if name == "t3_queue" {
				result = s.mcpQueue(r.Context(), args, caller)
			} else if name == "read_pull_request_guide" {
				result = s.mcpReadPullGuide(r.Context(), caller, args)
			} else if name == "ci_logs" {
				result = s.mcpCheckLogs(r.Context(), caller, args)
			} else if name == "pull_request_read" {
				result = s.mcpPullRead(r.Context(), args, caller)
			} else if isMcpPullLinkWrite(name) || name == "watch_pull_request" || name == "unwatch_pull_request" {
				result = s.mcpPullLink(r.Context(), caller, name, args)
			} else if name == "list_thread_pull_requests" {
				result = s.mcpThreadPulls(r.Context(), caller, args)
			} else if name == "pull_request_list" {
				result = s.mcpPullList(r.Context(), args, caller)
			} else if mcpForgeWriteTool(name) {
				if name == "pull_request_create" && stateless {
					caller.hookForm = supportsMCPForm(asObject(asObject(params["_meta"])[mcpMeta+"clientCapabilities"]))
					if state, ok := params["requestState"].(string); ok {
						caller.hookState = state
						caller.hookReply = rawString(asObject(asObject(params["inputResponses"])["push-hooks"]), "action")
					}
				}
				if session != nil {
					caller.hookForm = session.form
				}
				result = s.mcpPullWrite(r.Context(), name, args, caller)
				if session != nil && result["resultType"] == "input_required" {
					s.legacyPullElicitation(rpc, r, session, caller, args, result)
					return
				}
			} else {
				result, issue = s.mcpReadCall(r.Context(), caller, name, args)
			}
			if name == "t3_thread_launch" && caller.thread != "" && args["notifyOnCompletion"] == true && result["isError"] == false {
				s.watchLaunch(caller, str(args, "environmentId"), result)
			}
			if issue != "" {
				if stateless {
					result = mcpTextError(issue)
					result["_meta"] = object{"website.effect/toolError": object{"kind": "invalidInput"}}
					break
				}
				rpc.fail(200, -32602, issue, "")
				return
			}
			break
		}
		rpc.fail(200, -32602, "Tool '"+name+"' not found", "")
		return
	default:
		if stateless {
			if method == "prompts/list" {
				rpc.fail(404, -32601, "Method not found", "")
			} else {
				rpc.fail(404, -32601, "Method not found: "+method, "MethodNotFound")
			}
		} else {
			rpc.fail(200, -32601, "Method not found: "+method, "")
		}
		return
	}
	if stateless || result["isError"] == true {
		meta := asObject(result["_meta"])
		if meta == nil {
			meta = object{}
		}
		if result["isError"] == true && meta["website.effect/toolError"] == nil {
			detail := object{"kind": "failure", "tag": "OrchestratorMcpFailure"}
			parts := providerRows(result["content"])
			if len(parts) > 0 {
				var payload object
				if json.Unmarshal([]byte(rawString(parts[0], "text")), &payload) == nil && rawString(payload, "_tag") != "" {
					detail["tag"] = payload["_tag"]
				}
			}
			meta["website.effect/toolError"] = detail
		}
		result["_meta"] = meta
	}
	if stateless {
		asObject(result["_meta"])[mcpMeta+"serverInfo"] = info
		if result["resultType"] == nil {
			result["resultType"] = "complete"
		}
		if method != "tools/call" {
			result["ttlMs"] = 0
			result["cacheScope"] = "private"
		}
	}
	writeJSON(rpc.w, 200, object{"jsonrpc": "2.0", "id": rpc.id, "result": result}, true)
}
