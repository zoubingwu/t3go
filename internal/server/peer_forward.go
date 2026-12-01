package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"maps"
	"regexp"
	"slices"
	"strings"
)

var peerBeforePositionRefused = regexp.MustCompile(`^Invalid parameters for tool 't3_thread_read': Unknown arguments? (?:"[^"]+", )*"beforePosition"(?:, "[^"]+")*\. Accepted arguments: `)

func (s *Server) forwardMcpTool(ctx context.Context, caller mcpCaller, name, id string, args object) object {
	fail := func(code, msg string) object {
		if name == "pull_request_merge" {
			return mcpTextError(msg)
		}
		return mcpToolFailure(code, msg)
	}
	if !s.linksEnabled() {
		return fail("capability_denied", "Linked environments is off on this machine, so no tool can act on another machine. Leave out environmentId to work here; the user can turn it on in Settings → Labs.")
	}
	write := name == "t3_thread_send" || name == "pull_request_merge" || name == "t3_queue" && args["action"] != "list" && args["action"] != "read"
	if write && caller.thread == "" && !slices.Contains(caller.Scopes, "orchestration:operate") {
		return fail("capability_denied", "This tool changes the environment, and this MCP client was approved for read-only access.")
	}
	var thread object
	if caller.thread != "" {
		var err error
		thread, err = s.mcpCallingThread(ctx, caller.thread)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (thread == nil || thread["deletedAt"] != nil) {
			return fail("thread_not_found", "The calling thread was not found.")
		}
		if err != nil {
			return fail("orchestration_error", "The operation could not be completed.")
		}
		if write && !liveMcpThread(thread) {
			return fail("parent_not_active", "The calling provider no longer owns an active thread run.")
		}
	}
	limits := caller.queueLimits(thread)
	if link := limits.link; link != nil && link["access"] != "full-access" {
		return fail("capability_denied", "This work was started from "+rawString(link, "label")+" through a linked environment, so it cannot use this environment's links. A link paired with full access is not limited this way.")
	}
	if caller.thread == "" && s.policy != nil {
		if mode := rawString(asObject(s.policy.data["limits"]), "maxRuntimeMode"); mode != "" && slices.Index(mcpRuntimeModes, mode) < slices.Index(mcpRuntimeModes, limits.mode) {
			limits.mode = mode
		}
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
		if v == nil && k != "beforeRunId" {
			delete(params, k)
			continue
		}
		if text, ok := v.(string); ok && k != "text" {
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
