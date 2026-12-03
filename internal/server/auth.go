package server

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"

	"t3go/internal/httpbody"
)

var standard = strings.Fields("orchestration:read orchestration:operate settings:write providers:manage environment:maintain preview:operate diagnostics:read terminal:read terminal:operate source-control:write filesystem:read filesystem:write relay:read access:read access:write relay:write")
var legacy = strings.Fields("orchestration:read orchestration:operate terminal:operate review:write access:read access:write relay:read relay:write")

const accessToken = "urn:ietf:params:oauth:token-type:access_token"

type claims struct {
	Version  int      `json:"v"`
	Kind     string   `json:"kind"`
	ID       string   `json:"sid"`
	Subject  string   `json:"sub"`
	Scopes   []string `json:"scopes,omitempty"`
	Method   string   `json:"method,omitempty"`
	Audience string   `json:"aud,omitempty"`
	Key      string   `json:"jkt,omitempty"`
	Ceiling  string   `json:"rtc,omitempty"`
	Peer     int      `json:"plk,omitempty"`
	Issued   int64    `json:"iat"`
	Expires  int64    `json:"exp"`
}

func signed(key []byte, payload any) string {
	p := base64.RawURLEncoding.EncodeToString([]byte(jsJSON(payload)))
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(p))
	return p + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}
func parseSigned(key []byte, token string) (claims, bool) {
	c, ok := decodeSignedClaims(key, token)
	return c, ok && c.Expires > time.Now().UnixMilli() && c.Key == "" && c.Ceiling == "" && c.Peer == 0
}
func decodeSignedClaims(key []byte, token string) (claims, bool) {
	var c claims
	p, s, ok := strings.Cut(token, ".")
	if !ok {
		return c, false
	}
	m := hmac.New(sha256.New, key)
	m.Write([]byte(p))
	sig, e := base64.RawURLEncoding.DecodeString(s)
	if e != nil || !hmac.Equal(m.Sum(nil), sig) {
		return c, false
	}
	b, e := base64.RawURLEncoding.DecodeString(p)
	if e != nil || json.Unmarshal(b, &c) != nil {
		return c, false
	}
	return c, (c.Version == 1 || c.Version == 2) && c.ID != ""
}
func (s *Server) cookieName() string {
	if s.Mode == "desktop" {
		return fmt.Sprintf("t3_session_%d", s.Port)
	}
	if !loopback(s.Host) && s.DevURL == "" {
		sum := sha256.Sum256([]byte(s.id))
		return fmt.Sprintf("t3_session_%x", sum[:6])
	}
	sum := sha256.Sum256([]byte(s.dir))
	return fmt.Sprintf("t3_session_%d_%x", s.Port, sum[:6])
}
func loopback(h string) bool {
	return localBindHost(h) != ""
}
func (s *Server) authDescriptor() object {
	policy := "loopback-browser"
	bootstrap := []string{"one-time-token"}
	if !loopback(s.Host) {
		policy = "remote-reachable"
	}
	if s.Mode == "desktop" {
		bootstrap = []string{"desktop-bootstrap"}
		if loopback(s.Host) {
			policy = "desktop-managed-local"
		} else {
			bootstrap = append(bootstrap, "one-time-token")
		}
	}
	return object{"policy": policy, "bootstrapMethods": bootstrap, "sessionMethods": []string{"browser-session-cookie", "bearer-access-token"}, "sessionCookieName": s.cookieName(), "serverUpdateScope": "environment:maintain"}
}
func (s *Server) authenticate(r *http.Request, ws bool) (claims, bool) {
	aud := ""
	if ws {
		aud = "rpc"
	}
	return s.authenticateFor(r, aud)
}
func (s *Server) authenticateFor(r *http.Request, audience string) (claims, bool) {
	token := ""
	kind := "session"
	method := "browser-session-cookie"
	if audience != "" && r.URL.Query().Has("wsTicket") {
		token = r.URL.Query().Get("wsTicket")
		kind = "websocket"
	} else if cookie, err := r.Cookie(s.cookieName()); err == nil && cookie.Value != "" {
		if !s.cookieOriginAllowed(r) {
			return claims{}, false
		}
		token = cookie.Value
	} else if h := r.Header.Get("Authorization"); h != "" {
		p, v, ok := strings.Cut(h, " ")
		if !ok || !strings.EqualFold(p, "Bearer") {
			return claims{}, false
		}
		token = v
		method = "bearer-access-token"
	}
	c, ok := parseSigned(s.key, token)
	if !ok || c.Kind != kind || (kind == "websocket" && c.Audience != "" && c.Audience != audience) {
		return claims{}, false
	}
	var sub, scopes, dbMethod, exp string
	err := s.db.QueryRow(`SELECT subject,scopes,method,expires_at FROM auth_sessions WHERE session_id=? AND revoked_at IS NULL AND proof_key_thumbprint IS NULL AND expires_at>?`, c.ID, now()).Scan(&sub, &scopes, &dbMethod, &exp)
	if err != nil || sub == "mcp-client" || c.Subject == "mcp-client" || dbMethod == "dpop-access-token" || (kind == "session" && (c.Method != method || dbMethod != method)) {
		return claims{}, false
	}
	if kind == "websocket" {
		if strings.Contains(sub, "peer-link") {
			return claims{}, false
		}
		c.Subject = sub
		c.Method = dbMethod
	}
	var held []string
	if json.Unmarshal([]byte(scopes), &held) != nil {
		return claims{}, false
	}
	if kind == "websocket" && c.Scopes == nil {
		c.Scopes = held
	} else {
		c.Scopes = slices.DeleteFunc(c.Scopes, func(v string) bool { return !slices.Contains(held, v) })
	}
	return c, true
}
func response(w http.ResponseWriter, status int, v any) {
	writeJSON(w, status, v, false)
}

func writeJSON(w http.ResponseWriter, status int, v any, framed bool) {
	w.Header().Set("Content-Type", "application/json")
	raw, err := encodeJSON(v, framed)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	httpbody.Bytes(w, status, raw)
}

func encodeJSON(v any, framed bool) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	raw := b.Bytes()
	if !framed {
		raw = raw[:len(raw)-1]
	}
	return jsonLineSeparators(raw), nil
}

// JSON.stringify emits line and paragraph separators literally. Consume each
// escape as a unit so that a user string containing "\\u2028" stays intact.
func jsonLineSeparators(raw []byte) []byte {
	if !bytes.Contains(raw, []byte(`\u202`)) {
		return raw
	}
	out := raw[:0]
	for {
		i := bytes.IndexByte(raw, '\\')
		if i < 0 {
			return append(out, raw...)
		}
		out = append(out, raw[:i]...)
		raw = raw[i:]
		switch {
		case bytes.HasPrefix(raw, []byte(`\u2028`)):
			out = append(out, "\u2028"...)
			raw = raw[6:]
		case bytes.HasPrefix(raw, []byte(`\u2029`)):
			out = append(out, "\u2029"...)
			raw = raw[6:]
		default:
			out = append(out, raw[:2]...)
			raw = raw[2:]
		}
	}
}

func (s *Server) authErr(w http.ResponseWriter, reason string) {
	response(w, 401, object{"_tag": "EnvironmentAuthInvalidError", "code": "auth_invalid", "reason": reason, "traceId": s.trace.span("http.environment.authenticate", time.Now(), true, s.traceRPC, object{})})
}
func parentScope(scope string) string {
	switch scope {
	case "filesystem:read", "diagnostics:read":
		return "orchestration:read"
	case "settings:write", "providers:manage", "environment:maintain", "preview:operate", "source-control:write", "filesystem:write":
		return "orchestration:operate"
	case "terminal:read":
		return "terminal:operate"
	case "relay:configure":
		return "relay:write"
	}
	return scope
}
func (s *Server) scopeErr(w http.ResponseWriter, scope string) {
	response(w, 403, object{"_tag": "EnvironmentScopeRequiredError", "code": "insufficient_scope", "requiredScope": parentScope(scope), "requiredPermission": scope, "traceId": s.trace.span("http.environment.authorize", time.Now(), true, s.traceRPC, object{})})
}
func (s *Server) require(w http.ResponseWriter, r *http.Request, scope string) (claims, bool) {
	c, ok := s.authenticate(r, false)
	if !ok {
		reason := "missing_credential"
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			reason = "invalid_credential"
		}
		s.authErr(w, reason)
		return c, false
	}
	return c, s.requireScope(w, c, scope)
}
func (s *Server) requireScope(w http.ResponseWriter, c claims, scope string) bool {
	if scope != "" && !slices.Contains(c.Scopes, scope) {
		s.scopeErr(w, scope)
		return false
	}
	return true
}

func (s *Server) requireOrchestrationRead(w http.ResponseWriter, r *http.Request) bool {
	// HTTP API authentication precedes header decoding. Permission checks run inside the endpoint.
	c, ok := s.require(w, r, "")
	if !ok {
		return false
	}
	if r.Header.Get("x-t3-orchestration-protocol") != "2" {
		w.WriteHeader(http.StatusBadRequest)
		return false
	}
	return s.requireScope(w, c, "orchestration:read")
}
func authResponse(c claims) object {
	scopes := []string{}
	for _, v := range c.Scopes {
		if slices.Contains(legacy, v) {
			scopes = append(scopes, v)
		}
	}
	return object{"authenticated": true, "sessionMethod": c.Method, "scopes": scopes, "permissions": c.Scopes, "expiresAt": iso(time.UnixMilli(c.Expires))}
}

const defaultPairTTL pairingMillis = 5 * 60 * 1000

var invalidPairDate = errors.New("Invalid time value")

const pairAlphabet = "23456789ABCDEFGHJKLMNPQRSTUVWXYZ"

func normalizePairCredential(code string) string {
	compact := strings.Map(func(r rune) rune {
		if r == '-' || r == '\uFEFF' || unicode.IsSpace(r) {
			return -1
		}
		if r >= 'a' && r <= 'z' {
			return r - 'a' + 'A'
		}
		return r
	}, code)
	if len(compact) == 12 && strings.Trim(compact, pairAlphabet) == "" {
		return compact
	}
	return code
}

func (s *Server) revokePairing(id string) (sql.Result, error) {
	s.accessWrites.Lock()
	defer s.accessWrites.Unlock()
	res, err := s.db.Exec(`UPDATE auth_pairing_links SET revoked_at=?, connect_denied=requires_connect_approval
 WHERE id=? AND consumed_at IS NULL AND revoked_at IS NULL AND NOT (
 requires_connect_approval=1 AND proof_key_thumbprint IN (SELECT proof_key_thumbprint FROM auth_connect_devices))`, now(), id)
	if err == nil {
		if n, e := res.RowsAffected(); e == nil && n > 0 {
			s.publishAccess(pairingRemoved(id))
		}
	}
	return res, err
}
func (s *Server) pairing(scopes []string, subject, label string, ttl pairingMillis) (object, error) {
	buf := make([]byte, 12)
	rand.Read(buf)
	for i, b := range buf {
		buf[i] = pairAlphabet[int(b)%len(pairAlphabet)]
	}
	credential := string(buf)
	if name, ok := strings.CutPrefix(subject, "mcp-approval:"); ok {
		if prefix := approvalCodePrefixes[name]; prefix != "" {
			credential = prefix + "-" + credential
		}
	}
	id, t := uuid.NewString(), time.Now()
	expires := float64(t.UnixMilli()) + float64(ttl)
	if math.Abs(expires) > 8.64e15 {
		return nil, invalidPairDate
	}
	exp := iso(time.UnixMilli(int64(expires)))
	s.accessWrites.Lock()
	defer s.accessWrites.Unlock()
	_, e := s.db.Exec(`INSERT INTO auth_pairing_links(id,credential,method,scopes,subject,label,created_at,expires_at) VALUES(?,?,'one-time-token',?,?,NULLIF(?,''),?,?)`, id, credential, jsonValue(scopes), subject, label, iso(t), exp)
	v := object{"id": id, "credential": credential, "expiresAt": exp}
	if label != "" {
		v["label"] = label
	}
	if e == nil && !strings.HasPrefix(subject, "mcp-approval:") {
		link := storedPairing{subject: subject, pairingOutput: pairingOutput{ID: id, Label: label, Scopes: scopes, Created: iso(t), Expires: exp}}
		s.publishAccess(accessChange{"pairingLinkUpserted", link.accessPayload()})
	}
	return v, e
}

var invalidGrant = errors.New("invalid bootstrap credential")
var scopeNotGranted = errors.New("requested scopes are not granted")

func requestedGrantScopes(raw string) []string {
	var scopes []string
	for part := range strings.SplitSeq(raw, " ") {
		if part == "" || strings.ContainsFunc(part, func(ch rune) bool {
			return ch < 0x21 || ch > 0x7e || ch == '"' || ch == '\\'
		}) {
			return nil
		}
		if slices.Contains(grantScopes, part) && !slices.Contains(scopes, part) {
			scopes = append(scopes, part)
		}
	}
	return scopes
}

func (s *Server) exchange(code, method string, requested []string, r *http.Request, client cliClient) (claims, error) {
	s.accessWrites.Lock()
	defer s.accessWrites.Unlock()
	var previous string
	if method == "browser-session-cookie" {
		if c, ok := s.authenticate(r, false); ok && c.Method == method {
			previous = c.ID
		}
	}
	tx, e := s.db.Begin()
	if e != nil {
		return claims{}, e
	}
	defer tx.Rollback()
	var scopes, subject, linkID, label string
	if s.acceptDesktopToken(code) {
		subject = "desktop-bootstrap"
		scopes = jsonValue(append(append([]string{}, standard...), "relay:configure"))
	} else {
		e = tx.QueryRow(`UPDATE auth_pairing_links SET consumed_at=? WHERE credential=? AND consumed_at IS NULL AND revoked_at IS NULL AND expires_at>? AND proof_key_thumbprint IS NULL AND requires_connect_approval=0 AND connect_denied=0 AND subject IN ('one-time-token','administrative-bootstrap') RETURNING scopes,subject,id,COALESCE(label,'')`, now(), normalizePairCredential(code), now()).Scan(&scopes, &subject, &linkID, &label)
		if errors.Is(e, sql.ErrNoRows) {
			return claims{}, invalidGrant
		}
		if e != nil {
			return claims{}, e
		}
	}
	t := time.Now()
	c := claims{Version: 1, Kind: "session", ID: uuid.NewString(), Method: method, Subject: subject, Issued: t.UnixMilli(), Expires: t.Add(30 * 24 * time.Hour).UnixMilli()}
	if e = json.Unmarshal([]byte(scopes), &c.Scopes); e != nil {
		return c, e
	}
	if requested != nil {
		var granted []string
		for _, v := range requested {
			if slices.Contains(c.Scopes, v) && !slices.Contains(granted, v) {
				granted = append(granted, v)
			}
		}
		if len(granted) == 0 {
			return c, scopeNotGranted
		}
		c.Scopes = granted
	}
	if label != "" {
		client.Label = label
	}
	var replaced []string
	if previous != "" || subject == "desktop-bootstrap" && method == "bearer-access-token" {
		column, key := "session_id", previous
		if previous == "" {
			column, key = "subject", subject
		}
		replaced, e = queryIDs(r.Context(), tx, "UPDATE auth_sessions SET revoked_at=? WHERE "+column+"=? AND method=? AND revoked_at IS NULL AND expires_at>? RETURNING session_id", iso(t), key, method, iso(t))
		if e != nil {
			return c, e
		}
	}
	_, e = tx.Exec(`INSERT INTO auth_sessions(session_id,subject,scopes,method,client_label,client_device_type,client_ip_address,client_user_agent,client_os,client_browser,issued_at,expires_at)
	 VALUES(?,?,?,?,NULLIF(?,''),?,NULLIF(?,''),NULLIF(?,''),NULLIF(?,''),NULLIF(?,''),?,?)`, c.ID, subject, jsonValue(c.Scopes), method, client.Label, client.Device, client.IP, client.UserAgent, client.OS, client.Browser, iso(t), iso(time.UnixMilli(c.Expires)))
	if e != nil {
		return c, e
	}
	if e = tx.Commit(); e != nil {
		return c, e
	}
	if linkID != "" {
		s.publishAccess(pairingRemoved(linkID))
	}
	s.endSessions(replaced)
	s.publishSessionState(c.ID, false)
	return c, nil
}
func noStore(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
}
func (s *Server) session(w http.ResponseWriter, r *http.Request) {
	v := object{"authenticated": false}
	if c, ok := s.authenticate(r, false); ok {
		v = authResponse(c)
		v["sessionId"] = c.ID
	}
	v["auth"] = s.authDescriptor()
	noStore(w)
	response(w, 200, v)
}
func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	r.Body = http.MaxBytesReader(w, r.Body, 65536)
	method := "browser-session-cookie"
	var input struct{ Credential string }
	var requested []string
	client := requestClient(r)
	if r.URL.Path == "/oauth/token" {
		method = "bearer-access-token"
		if r.ParseForm() != nil || r.PostForm.Get("grant_type") != "urn:ietf:params:oauth:grant-type:token-exchange" || r.PostForm.Get("requested_token_type") != accessToken || r.PostForm.Get("subject_token_type") != "urn:t3:params:oauth:token-type:environment-bootstrap" || r.Header.Get("DPoP") != "" {
			s.authErr(w, "invalid_credential")
			return
		}
		for name, field := range map[string]*string{"client_label": &client.Label, "client_device_type": &client.Device, "client_os": &client.OS} {
			if r.PostForm.Has(name) {
				v := strings.Trim(r.PostForm.Get(name), jsWhitespace)
				if v == "" || name == "client_device_type" && !validDevice(v) {
					w.WriteHeader(400)
					return
				}
				*field = v
			}
		}
		input.Credential = r.PostForm.Get("subject_token")
		if r.PostForm.Has("scope") {
			raw := strings.Trim(r.PostForm.Get("scope"), jsWhitespace)
			if raw == "" {
				w.WriteHeader(400)
				return
			}
			requested = requestedGrantScopes(raw)
			if len(requested) == 0 {
				s.tokenScopeError(w, "invalid_scope")
				return
			}
		}
	} else if json.NewDecoder(r.Body).Decode(&input) != nil {
		http.Error(w, "Bad Request", 400)
		return
	}
	c, e := s.exchange(input.Credential, method, requested, r, client)
	if errors.Is(e, scopeNotGranted) {
		s.tokenScopeError(w, "scope_not_granted")
		return
	}
	if errors.Is(e, invalidGrant) {
		s.authErr(w, "invalid_credential")
		return
	}
	if e != nil {
		http.Error(w, "session issuance failed", 500)
		return
	}
	token := signed(s.key, c)
	if method == "bearer-access-token" {
		response(w, 200, object{"access_token": token, "issued_token_type": accessToken, "token_type": "Bearer", "scope": strings.Join(c.Scopes, " "), "expires_in": (c.Expires - time.Now().UnixMilli()) / 1000})
		return
	}
	http.SetCookie(w, &http.Cookie{Name: s.cookieName(), Value: token, HttpOnly: true, Secure: r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"), SameSite: http.SameSiteLaxMode, Path: "/", Expires: time.UnixMilli(c.Expires)})
	response(w, 200, authResponse(c))
}
func (s *Server) tokenScopeError(w http.ResponseWriter, reason string) {
	response(w, 400, object{"_tag": "EnvironmentRequestInvalidError", "code": "invalid_request", "reason": reason, "traceId": s.trace.span("http.environment.auth.token", time.Now(), true, s.traceRPC, object{})})
}

func (s *Server) ticket(w http.ResponseWriter, r *http.Request) {
	c, ok := s.require(w, r, "")
	if !ok {
		return
	}
	use := r.PathValue("use")
	if use != "" && use != "media" && use != "rpc" {
		http.Error(w, "Bad Request", 400)
		return
	}
	t := time.Now()
	ticket := object{"v": 1, "kind": "websocket", "sid": c.ID, "scopes": c.Scopes, "iat": t.UnixMilli(), "exp": t.Add(5 * time.Minute).UnixMilli()}
	if use != "" {
		ticket["aud"] = use
	}
	noStore(w)
	response(w, 200, object{"ticket": signed(s.key, ticket), "expiresAt": iso(t.Add(5 * time.Minute))})
}
