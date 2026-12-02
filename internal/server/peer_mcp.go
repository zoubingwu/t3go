package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"time"
)

const peerStoppedAnswering = "The linked environment stopped answering."
const peerNoLongerAccepts = "The linked environment no longer accepts this link. It may have been revoked there; link it again."
const peerLabsDisabled = "The linked environment has Linked environments turned off. Turn it on in its Settings → Labs."

type peerMcpCall struct {
	peer                   resolvedPeer
	id, tool, mode, sender string
	args                   object
}

// An MCP-level refusal means the peer answered. Transport and protocol failures also update last_error.
type peerMcpReply struct {
	value     string
	failure   *mcpRefusal
	lastError string
}

func peerMcpFailed(code, msg string) peerMcpReply {
	return peerMcpReply{failure: &mcpRefusal{code, msg}, lastError: msg}
}

func (p peerMcpCall) post(ctx context.Context, session string, body object) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.peer.origin+"/mcp", strings.NewReader(jsJSON(body)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+p.peer.token)
	req.Header.Set("T3-Mode-Limit", p.mode)
	if session != "" {
		req.Header.Set("Mcp-Session-Id", session)
		req.Header.Set("Mcp-Protocol-Version", mcpLegacy)
	}
	if body["method"] == "tools/call" && p.sender != "" {
		req.Header.Set("T3-Sender-Thread", p.sender)
	}
	return peerHTTP.Do(req)
}

func (s *Server) recordPeerExpiry(ctx context.Context, id, header string) {
	if ms, ok := legacyTime(header); ok {
		expiry := iso(time.UnixMilli(ms))
		_, _ = s.db.ExecContext(ctx, "UPDATE peer_environment_links SET expires_at=? WHERE environment_id=? AND expires_at<?", expiry, id, expiry)
	}
}

func (p peerMcpCall) dropped(ctx context.Context) peerMcpReply {
	r := peerMcpFailed("orchestration_error", peerStoppedAnswering)
	r.lastError = "Transport error (POST " + p.peer.origin + "/mcp)"
	if ctx.Err() == context.DeadlineExceeded {
		r.lastError = "Operation timed out"
	}
	return r
}

func (s *Server) openPeerMcp(ctx context.Context, p peerMcpCall) (string, peerMcpReply) {
	origin, _ := url.Parse(p.peer.origin)
	ctx, cancel := context.WithTimeout(ctx, peerAddressTimeout(origin.Hostname()))
	defer cancel()
	reply, err := p.post(ctx, "", object{"jsonrpc": "2.0", "id": 0, "method": "initialize", "params": object{"protocolVersion": mcpLegacy, "capabilities": object{}, "clientInfo": object{"name": "t3code-peer", "version": "1"}}})
	if err != nil {
		return "", p.dropped(ctx)
	}
	session := reply.Header.Get("Mcp-Session-Id")
	reply.Body.Close()
	switch reply.StatusCode {
	case 401:
		return "", peerMcpFailed("capability_denied", peerNoLongerAccepts)
	case 403:
		return "", peerMcpFailed("orchestration_error", peerLabsDisabled)
	}
	if reply.StatusCode != 200 || session == "" {
		return "", peerMcpFailed("orchestration_error", fmt.Sprintf("The linked environment refused to start an MCP session (HTTP %d).", reply.StatusCode))
	}
	s.recordPeerExpiry(ctx, p.id, reply.Header.Get("T3-Link-Expires-At"))
	ack, err := p.post(ctx, session, object{"jsonrpc": "2.0", "method": "notifications/initialized"})
	if err != nil {
		return "", p.dropped(ctx)
	}
	ack.Body.Close()
	return session, peerMcpReply{}
}

func (s *Server) callPeerMcp(ctx context.Context, p peerMcpCall) peerMcpReply {
	key := p.id + " " + p.peer.origin
	cached, _ := s.peerMcpSessions.Load(key)
	session, _ := cached.(string)
	body := object{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": object{"name": p.tool, "arguments": p.args}}
	for attempt := 0; ; attempt++ {
		if session == "" {
			var failure peerMcpReply
			session, failure = s.openPeerMcp(ctx, p)
			if failure.failure != nil {
				return failure
			}
			s.peerMcpSessions.Store(key, session)
		}
		resp, err := p.post(ctx, session, body)
		if err != nil {
			return p.dropped(ctx)
		}
		if resp.StatusCode == 404 && attempt == 0 {
			resp.Body.Close()
			s.peerMcpSessions.CompareAndDelete(key, session)
			session = ""
			continue
		}
		defer resp.Body.Close()
		switch resp.StatusCode {
		case 401:
			return peerMcpFailed("capability_denied", peerNoLongerAccepts)
		case 403:
			return peerMcpFailed("orchestration_error", peerLabsDisabled)
		case 200:
			s.recordPeerExpiry(ctx, p.id, resp.Header.Get("T3-Link-Expires-At"))
		default:
			return peerMcpFailed("orchestration_error", fmt.Sprintf("The linked environment answered HTTP %d.", resp.StatusCode))
		}
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			return p.dropped(ctx)
		}
		return decodePeerMcp(p.tool, raw, resp.Header.Get("Content-Type"))
	}
}

func decodePeerMcp(tool string, raw []byte, contentType string) peerMcpReply {
	if strings.Contains(contentType, "text/event-stream") {
		var data strings.Builder
		for line := range strings.SplitSeq(string(raw), "\n") {
			if value, ok := strings.CutPrefix(line, "data:"); ok {
				data.WriteString(strings.Trim(value, jsWhitespace))
			}
		}
		raw = []byte(data.String())
	}
	invalid := func() peerMcpReply {
		return peerMcpFailed("orchestration_error", "The linked environment answered in an unexpected shape.")
	}
	var frame object
	if json.Unmarshal(raw, &frame) != nil || frame == nil {
		return invalid()
	}
	remoteError := func(code, message string) peerMcpReply { return peerMcpReply{failure: &mcpRefusal{code, message}} }
	if obj := frame["error"]; obj != nil {
		e := asObject(obj)
		message, ok := e["message"].(string)
		_, code := e["code"].(float64)
		if !ok || !code {
			return invalid()
		}
		return remoteError("invalid_request", message)
	}
	if frame["result"] == nil {
		return peerMcpFailed("invalid_request", "The linked environment returned no result.")
	}
	result := asObject(frame["result"])
	parts, ok := result["content"].([]any)
	if !ok {
		return invalid()
	}
	if v := result["isError"]; v != nil {
		if _, ok := v.(bool); !ok {
			return invalid()
		}
	}
	var b strings.Builder
	for _, part := range parts {
		p := asObject(part)
		if _, ok := p["type"].(string); !ok {
			return invalid()
		}
		if v := p["text"]; v != nil {
			txt, ok := v.(string)
			if !ok {
				return invalid()
			}
			b.WriteString(txt)
		}
	}
	text := b.String()
	if result["isError"] == true {
		var f object
		if json.Unmarshal([]byte(text), &f) == nil {
			code := rawString(f, "code")
			msg, ok := f["message"].(string)
			if _, valid := decodeStoredShape(storageContracts.Roots["PeerMcpFailureCode"], code, ""); valid && ok {
				return remoteError(code, msg)
			}
		}
		if text == "" {
			text = "The linked environment refused the call."
		}
		return remoteError("orchestration_error", text)
	}
	var value any
	root := storageContracts.Roots["peer-result:"+tool]
	if json.Unmarshal([]byte(text), &value) == nil {
		if decoded, ok := decodeStoredShape(root, value, ""); ok {
			// The environment preference encoder omits the inherited mode.
			if tool == "t3_environment_read" || tool == "t3_environment_preferences_update" {
				prefs := asObject(decoded)
				if tool == "t3_environment_read" {
					prefs = asObject(prefs["preferences"])
				}
				if prefs["defaultThreadEnvMode"] == nil {
					delete(prefs, "defaultThreadEnvMode")
				}
			}
			if reflect.DeepEqual(decoded, value) {
				normalized, _ := legacyJSONStringify([]byte(text))
				return peerMcpReply{value: normalized}
			}
			return peerMcpReply{value: jsJSON(decoded)}
		}
	}
	return peerMcpFailed("orchestration_error", "The linked environment's answer did not match this version. Update both environments.")
}
