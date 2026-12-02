package server

import (
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

func mcpBearer(r *http.Request) string {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.Trim(token, jsWhitespace)
}

type mcpCaller struct {
	browser              bool
	hookAttempts         int
	hookDigest           string
	hookForm             bool
	hookState, hookReply string
	claims
	label, thread, provider, namespace string
	limitMode, limitInteraction        string
	linkedSender                       object
}

func (s *Server) mcpSession(r *http.Request, token string) (mcpCaller, string, bool) {
	if caller, ok := s.mcpThreads.resolve(token); ok {
		return caller, "", true
	}
	caller, expiry, err := s.mcpClientSession(r, token)
	return caller, expiry, err == nil
}

func (s *Server) mcpClientSession(r *http.Request, token string) (mcpCaller, string, error) {
	c, ok := decodeSignedClaims(s.key, token)
	current := time.Now()
	if !ok || c.Kind != "session" || c.Subject != "mcp-client" || c.Method != "bearer-access-token" || c.Key != "" || (c.Peer != 1 && c.Expires <= current.UnixMilli()) {
		return mcpCaller{}, "", invalidGrant
	}
	var expiry, scopes, label string
	err := s.db.QueryRowContext(r.Context(), "SELECT expires_at,scopes,COALESCE(client_label,'MCP client') FROM auth_sessions WHERE session_id=? AND revoked_at IS NULL", c.ID).Scan(&expiry, &scopes, &label)
	if err == nil {
		c.Scopes, err = storedScopes(scopes)
	}
	caller := mcpCaller{claims: c, label: label}
	if err != nil || c.Peer != 1 {
		if errors.Is(err, sql.ErrNoRows) {
			err = invalidGrant
		}
		return caller, "", err
	}
	if expiry <= iso(current) {
		return mcpCaller{}, "", invalidGrant
	}
	if expiry <= iso(current.Add(29*24*time.Hour)) {
		// A concurrent renewal keeps its deadline, while revocation always wins.
		err = s.db.QueryRowContext(r.Context(), `UPDATE auth_sessions SET expires_at = CASE WHEN expires_at <= ? THEN ? ELSE expires_at END WHERE session_id=? AND revoked_at IS NULL AND expires_at>? RETURNING expires_at`,
			iso(current.Add(29*24*time.Hour)), iso(current.Add(30*24*time.Hour)), c.ID, iso(current)).Scan(&expiry)
	}
	if errors.Is(err, sql.ErrNoRows) {
		err = invalidGrant
	}
	return caller, expiry, err
}

func mcpUnauthorized(w http.ResponseWriter, r *http.Request, token string) {
	var parts []string
	if token == "" || strings.Contains(token, ".") {
		parts = append(parts, `resource_metadata="`+mcpIssuer(r)+resourceDiscovery+`/mcp"`)
	}
	if token != "" {
		parts = append(parts, `error="invalid_token"`)
	}
	w.Header().Set("WWW-Authenticate", "Bearer "+strings.Join(parts, ", "))
	w.Header().Set("Cache-Control", "no-store")
	response(w, 401, object{"error": "invalid_mcp_credential", "message": "A valid T3 Code MCP credential is required."})
}

func mcpMediaTypes(header string) []string {
	var types []string
	for part := range strings.SplitSeq(strings.ToLower(header), ",") {
		media, params, _ := strings.Cut(part, ";")
		valid := true
		for param := range strings.SplitSeq(params, ";") {
			if q, ok := strings.CutPrefix(strings.TrimSpace(param), "q="); ok {
				n, ok := jsNumber(q)
				valid = ok && n > 0 && n <= 1
				break
			}
		}
		if valid {
			types = append(types, strings.TrimSpace(media))
		}
	}
	return types
}

func mcpLinkedSender(header string) object {
	parts := strings.SplitN(strings.Trim(header, jsWhitespace), "/", 4)
	if len(parts) != 3 {
		return nil
	}
	for i, part := range parts {
		v, err := url.PathUnescape(part)
		if err != nil || !utf8.ValidString(v) {
			return nil
		}
		if i < 2 {
			v = strings.Trim(v, jsWhitespace)
			if v == "" {
				return nil
			}
		}
		parts[i] = v
	}
	return object{"environmentId": parts[0], "threadId": parts[1], "title": parts[2]}
}

func (s *Server) mcpHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Values("Origin") != nil {
		w.WriteHeader(403)
		return
	}
	token := mcpBearer(r)
	c, expiry, ok := s.mcpSession(r, token)
	if !ok {
		mcpUnauthorized(w, r, token)
		return
	}
	if r.Header.Values("T3-Mode-Limit") != nil {
		mode, interaction, _ := strings.Cut(strings.Trim(r.Header.Get("T3-Mode-Limit"), jsWhitespace), "/")
		if !slices.Contains([]string{"approval-required", "auto-accept-edits", "auto", "full-access"}, mode) || (interaction != "default" && interaction != "plan") {
			w.Header().Set("Cache-Control", "no-store")
			response(w, 400, object{"error": "invalid_mode_limit", "message": "T3-Mode-Limit must be <runtimeMode>/<interactionMode>, e.g. auto/default."})
			return
		}
		c.limitMode, c.limitInteraction = mode, interaction
	}
	if c.Peer == 1 {
		settings, err := readSettingsData(s.settingsPath())
		if err != nil || settings["linkedEnvironmentsEnabled"] != true {
			w.Header().Set("Cache-Control", "no-store")
			response(w, 403, object{"error": "linked_environments_off", "message": "Linked environments is off on this machine. Turn it on in its Settings → Labs."})
			return
		}
		c.linkedSender = mcpLinkedSender(r.Header.Get("T3-Sender-Thread"))
		w.Header().Set("T3-Link-Expires-At", expiry)
	}
	switch r.Method {
	case "POST":
		s.mcpPost(w, r, c)
	case "DELETE":
		id := r.Header.Get("Mcp-Session-Id")
		if r.Header.Values("Mcp-Session-Id") == nil {
			w.WriteHeader(400)
			return
		}
		if _, ok := s.mcpSessions.Load(id); !ok {
			w.WriteHeader(404)
			return
		}
		if v := r.Header.Values("Mcp-Protocol-Version"); v != nil && v[0] != mcpLegacy {
			w.WriteHeader(400)
			return
		}
		session, ok := s.mcpSessions.LoadAndDelete(id)
		if !ok {
			w.WriteHeader(404)
			return
		}
		close(session.(*legacyMCPSession).done)
		w.WriteHeader(204)
	default:
		w.Header().Set("Allow", "POST, DELETE")
		w.WriteHeader(405)
	}
}
