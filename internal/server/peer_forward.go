package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"maps"
	"regexp"
	"strings"
)

var peerBeforePositionRefused = regexp.MustCompile(`^Invalid parameters for tool 't3_thread_read': Unknown arguments? (?:"[^"]+", )*"beforePosition"(?:, "[^"]+")*\. Accepted arguments: `)

func (s *Server) forwardMcpTool(ctx context.Context, caller mcpCaller, name, id string, args object) object {
	fail := func(code, msg string) object {
		if mcpForgeTool(name) {
			return mcpTextError(msg)
		}
		return mcpToolFailure(code, msg)
	}
	if !s.linksEnabled() {
		return fail("capability_denied", "Linked environments is off on this machine, so no tool can act on another machine. Leave out environmentId to work here; the user can turn it on in Settings → Labs.")
	}
	environmentWrite := name == "t3_mcp_server_update" || name == "t3_environment_preferences_update" || name == "run_scheduled_task_now"
	projectWrite := name == "t3_project_clone" || isMcpProjectMutation(name)
	write := name == "t3_thread_organize" || name == "t3_thread_update" || name == "t3_pending_request" && args["action"] == "respond" || name == "schedule_task" || name == "delete_scheduled_task" || environmentWrite || projectWrite || name == "t3_thread_configure" && args["modelSelection"] != nil || name == "t3_thread_transfer" && args["action"] != "status" || name == "t3_thread_launch" || name == "t3_thread_send" || name == "t3_thread_interrupt" || mcpForgeWriteTool(name) || name == "t3_queue" && args["action"] != "list" && args["action"] != "read"
	thread, limits, refusal := s.mcpLinkCaller(ctx, caller, write)
	if refusal != nil {
		return fail(refusal.code, refusal.message)
	}
	if name == "t3_thread_launch" {
		if _, _, failure := launchMcpModes(limits, args); failure != nil {
			return failure
		}
	}
	if (projectWrite || environmentWrite) && (limits.mode != "full-access" || limits.interaction != "default") {
		return fail("capability_denied", mcpEnvironmentAccessRequired)
	}
	if link := limits.link; link != nil && link["access"] != "full-access" {
		return fail("capability_denied", "This work was started from "+rawString(link, "label")+" through a linked environment, so it cannot use this environment's links. A link paired with full access is not limited this way.")
	}
	links, err := s.readPeerLinks(ctx, id)
	if err != nil {
		return fail("orchestration_error", err.Error())
	}
	if len(links) == 0 {
		return fail("invalid_request", "This environment is not linked to "+id+". t3_environment_links lists the linked ones.")
	}
	peer, err := s.resolvePeer(ctx, links[0])
	if err != nil {
		code := "orchestration_error"
		var f *rpcFailure
		if errors.As(err, &f) {
			switch f.value["reason"] {
			case "unknown_link":
				code = "invalid_request"
			case "expired", "incompatible":
				code = "capability_denied"
			}
		}
		s.recordPeerMcpOutcome(ctx, id, err.Error())
		return fail(code, err.Error())
	}
	params := maps.Clone(args)
	delete(params, "environmentId")
	for k, v := range params {
		if v == nil && k != "beforeRunId" && !isMcpProjectMutation(name) && !environmentWrite {
			delete(params, k)
			continue
		}
		if list, ok := v.([]any); ok && (name == "pull_request_update" || k == "urls" && name == "link_pull_requests") {
			params[k] = mcpUpdateNames(list)
			continue
		}
		if text, ok := v.(string); ok && k != "text" && k != "message" && !(name == "t3_thread_interrupt" && k == "reason") && (name != "list_thread_pull_requests" || k != "cursor") && (k != "body" || name == "pull_request_respond") {
			params[k] = strings.Trim(text, jsWhitespace)
		}
	}
	if key, ok := params["clientRequestId"].(string); ok {
		namespace := caller.namespace
		if caller.thread == "" {
			namespace = "client:" + caller.ID
		}
		hash := sha256.Sum256([]byte(namespace + "\n" + key))
		params["clientRequestId"] = "fwd:" + hex.EncodeToString(hash[:])
	}
	call := peerMcpCall{peer: peer, id: id, tool: name, mode: limits.mode + "/" + limits.interaction, args: params}
	if thread != nil {
		call.sender = launchIDPart(s.id) + "/" + launchIDPart(caller.thread) + "/" + launchIDPart(queueText(rawString(thread, "title"), 200))
	}
	newest := name == "t3_thread_read" && params["afterPosition"] == nil && params["beforePosition"] == nil
	if newest {
		params["beforePosition"] = 9007199254740991
	}
	reply := s.callPeerMcp(ctx, call)
	if newest && reply.failure != nil && reply.failure.code == "invalid_request" && peerBeforePositionRefused.MatchString(reply.failure.message) {
		delete(params, "beforePosition")
		reply = s.callPeerMcp(ctx, call)
	}
	s.recordPeerMcpOutcome(ctx, id, reply.lastError)
	if reply.failure != nil {
		return fail(reply.failure.code, reply.failure.message)
	}
	return mcpToolResult(reply.value)
}

func (s *Server) recordPeerMcpOutcome(ctx context.Context, id, message string) {
	if message == "" {
		s.recordPeerRead(ctx, id, nil)
		return
	}
	_, _ = s.db.ExecContext(ctx, "UPDATE peer_environment_links SET last_error=? WHERE environment_id=?", message, id)
}
