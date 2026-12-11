package server

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"
)

func scopeFields(o object, scopes []string) {
	old := []string{}
	for _, v := range scopes {
		if slices.Contains(legacy, v) {
			old = append(old, v)
		}
	}
	o["scopes"] = old
	o["permissions"] = scopes
}
func (s *Server) accessSnapshot(ctx context.Context, id string) (object, error) {
	pairs, e := s.activePairings(ctx, false)
	if e != nil {
		return nil, errors.New("Failed to list pairing links.")
	}
	devices, e := s.trustedDevices(ctx)
	if e != nil {
		return nil, errors.New("Failed to update T3 Connect devices.")
	}
	links := make([]object, 0, len(pairs))
	for _, p := range pairs {
		links = append(links, p.accessPayload())
	}
	active, e := s.listSessions(ctx)
	if e != nil {
		return nil, errors.New("Failed to list sessions.")
	}
	sessions := make([]object, 0, len(active))
	for _, v := range active {
		sessions = append(sessions, v.accessPayload(id))
	}
	return object{"clientSessions": sessions, "pairingLinks": links, "connectDevices": devices}, nil
}

func (p storedPairing) accessPayload() object {
	o := object{"id": p.ID, "subject": p.subject, "createdAt": p.Created, "expiresAt": p.Expires}
	if p.Label != "" {
		o["label"] = p.Label
	}
	if p.request != nil {
		o["connectDeviceRequest"] = p.request
	}
	scopeFields(o, p.Scopes)
	return o
}
func (v listedSession) accessPayload(id string) object {
	o := object{"sessionId": v.ID, "subject": v.Subject, "method": v.Method, "client": v.Client, "issuedAt": v.Issued, "expiresAt": v.Expires, "lastConnectedAt": v.Last, "connected": v.Connected, "current": v.ID == id}
	scopeFields(o, v.Scopes)
	return o
}

var approvalCodePrefixes = map[string]string{
	"read-only": "READ", "approval-required": "SUPERVISED", "auto-accept-edits": "EDITS", "auto": "AUTO", "full-access": "FULL",
}

func accessLevelScopes(level string) []string {
	scopes := []string{"orchestration:read"}
	if level != "read-only" {
		scopes = append(scopes, "orchestration:operate")
	}
	if level == "full-access" {
		scopes = append(scopes, "settings:write", "source-control:write")
	}
	return scopes
}

var accessRequestShape = map[string]string{
	"/api/auth/pairing-token":        "AuthCreatePairingCredentialInput",
	"/api/auth/pairing-links/revoke": "AuthRevokePairingLinkInput",
	"/api/auth/clients/revoke":       "AuthRevokeClientSessionInput",
	approveDevicePath:                "AuthApproveConnectDeviceInput",
	revokeDevicePath:                 "AuthRevokeConnectDeviceInput",
}

func (s *Server) accessRequest(w http.ResponseWriter, r *http.Request) (claims, object, bool) {
	c, ok := s.require(w, r, "")
	if !ok {
		return c, nil, false
	}
	var in object
	if name, hasBody := accessRequestShape[r.URL.Path]; hasBody {
		var raw any
		if err := readSingleJSON(w, r, &raw); err != nil {
			w.WriteHeader(400)
			return c, nil, false
		}
		v, valid := decodeStoredShape(storageContracts.Roots[name], raw, "")
		if !valid {
			w.WriteHeader(400)
			return c, nil, false
		}
		in = v.(object)
	}
	return c, in, s.requireScope(w, c, "access:write")
}

func (s *Server) access(w http.ResponseWriter, r *http.Request) {
	c, in, ok := s.accessRequest(w, r)
	if !ok {
		return
	}
	others := strings.HasSuffix(r.URL.Path, "revoke-others")
	if strings.HasSuffix(r.URL.Path, "pairing-token") {
		access, purpose := rawString(in, "access"), rawString(in, "purpose")
		var scopes []string
		if raw, ok := in["scopes"].([]any); ok {
			scopes = make([]string, 0, len(raw))
			for _, v := range raw {
				scopes = append(scopes, v.(string))
			}
		}
		subject := "one-time-token"
		if access != "" {
			scopes = accessLevelScopes(access)
			if purpose == "peer-link" {
				subject = "mcp-approval:peer-link:" + access
			} else {
				subject = "mcp-approval:" + access
			}
		} else if scopes == nil {
			scopes = standard
		}
		seen := map[string]bool{}
		for _, scope := range scopes {
			seen[scope] = true
		}
		if len(seen) == 0 || len(seen) != len(scopes) {
			response(w, 400, object{"_tag": "EnvironmentRequestInvalidError", "code": "invalid_request", "reason": "invalid_scope", "traceId": s.trace.span("http.environment.auth.pairingCredential", time.Now(), true, s.traceRPC, object{})})
			return
		}
		for _, v := range scopes {
			if !slices.Contains(c.Scopes, v) {
				s.scopeErr(w, v)
				return
			}
		}
		if !s.policy.allowsClient("remote") {
			response(w, 403, object{"_tag": "EnvironmentHttpForbiddenError", "message": s.policy.refuse("remote clients", cannotPair).Error()})
			return
		}
		v, e := s.pairing(scopes, subject, rawString(in, "label"), defaultPairTTL)
		if e != nil {
			response(w, 500, object{"_tag": "EnvironmentInternalError", "code": "internal_error", "reason": "pairing_credential_issuance_failed", "traceId": s.trace.span("http.environment.auth.pairingCredential", time.Now(), true, s.traceRPC, object{})})
			return
		}
		if access != "" {
			v["access"] = access
		}
		if purpose != "" {
			v["purpose"] = purpose
		}
		noStore(w)
		response(w, 200, v)
		return
	}
	var result object
	var err error
	reason := "client_session_revoke_failed"
	switch {
	case strings.Contains(r.URL.Path, "pairing-links"):
		reason = "pairing_link_revoke_failed"
		res, e := s.revokePairing(rawString(in, "id"))
		err = e
		if err == nil {
			n, e := res.RowsAffected()
			err = e
			result = object{"revoked": n > 0}
		}
	case others:
		n, e := s.revokeOtherClients(r.Context(), c.ID)
		err = e
		result = object{"revokedCount": n}
	default:
		if rawString(in, "sessionId") == c.ID {
			response(w, 403, object{"_tag": "EnvironmentOperationForbiddenError", "code": "operation_forbidden", "reason": "current_session_revoke_not_allowed", "traceId": s.trace.span("http.environment.auth.revokeClient", time.Now(), true, s.traceRPC, object{})})
			return
		}
		ok, e := s.revokeClientSession(r.Context(), c.ID, rawString(in, "sessionId"))
		err = e
		result = object{"revoked": ok}
	}
	if err != nil {
		response(w, 500, object{"_tag": "EnvironmentInternalError", "code": "internal_error", "reason": reason, "traceId": s.trace.span("http.environment.auth", time.Now(), true, s.traceRPC, object{})})
		return
	}
	response(w, 200, result)
}
func (s *Server) trackSocket(c *socket, expiresAt time.Time) func() {
	id := c.session.ID
	s.accessWrites.Lock()
	s.mu.Lock()
	if s.connections == nil {
		s.connections = make(map[string]map[*socket]bool)
	}
	first := len(s.connections[id]) == 0
	if first {
		s.connections[id] = make(map[*socket]bool)
	}
	s.connections[id][c] = true
	s.mu.Unlock()
	if !s.registeredSessionActive(id, first) {
		c.Close()
	} else {
		s.publishSessionState(id, false)
	}
	s.accessWrites.Unlock()
	stopExpiry := s.watchSessionExpiry(c.connectionCtx, id, expiresAt, c.Close)
	return func() {
		stopExpiry()
		s.accessWrites.Lock()
		defer s.accessWrites.Unlock()
		s.mu.Lock()
		delete(s.connections[id], c)
		if len(s.connections[id]) == 0 {
			delete(s.connections, id)
		}
		s.mu.Unlock()
		s.publishSessionState(id, true)
	}
}

// Renewal extends the stored deadline while an RPC or media socket is open.
func (s *Server) watchSessionExpiry(parent context.Context, id string, deadline time.Time, closeSession func()) context.CancelFunc {
	ctx, cancel := context.WithCancel(parent)
	go func() {
		timer := time.NewTimer(time.Until(deadline))
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				var expiry string
				err := s.db.QueryRowContext(ctx, "SELECT expires_at FROM auth_sessions WHERE session_id=? AND revoked_at IS NULL", id).Scan(&expiry)
				next, parseErr := time.Parse(time.RFC3339Nano, expiry)
				if err != nil || parseErr != nil || !next.After(time.Now()) {
					closeSession()
					return
				}
				timer.Reset(time.Until(next))
			}
		}
	}()
	return cancel
}

// Recheck after registration so a revocation during the WebSocket handshake
// either finds this socket or prevents it from becoming usable.
func (s *Server) registeredSessionActive(id string, first bool) bool {
	if !first {
		var live bool
		return s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM auth_sessions WHERE session_id=? AND revoked_at IS NULL)", id).Scan(&live) == nil && live
	}
	res, err := s.db.Exec("UPDATE auth_sessions SET last_connected_at=? WHERE session_id=? AND revoked_at IS NULL", now(), id)
	if err != nil {
		return false
	}
	n, err := res.RowsAffected()
	return err == nil && n > 0
}

func (c *socket) Close() { c.conn.CloseNow() }
