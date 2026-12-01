package server

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

type mcpGrant struct {
	client                               string
	label                                string
	peer                                 bool
	redirect, challenge, resource, level string
	expiry                               time.Time
}

var mcpVerifier = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)

const mcpInvalidCode = "The authorization code is invalid or expired."

func mcpDecisionFields(d object) bool {
	if d["_tag"] == "deny" {
		return true
	}
	if _, ok := approvalCodePrefixes[rawString(d, "access")]; !ok {
		return false
	}
	switch d["_tag"] {
	case "pairing-code":
		return strings.Trim(rawString(d, "code"), jsWhitespace) != ""
	case "browser-session":
		_, ok := d["csrfToken"].(string)
		return ok
	}
	return false
}
func mcpSameTag(a, b string) bool {
	x, e := base64.RawURLEncoding.DecodeString(strings.TrimRight(a, "="))
	y, f := base64.RawURLEncoding.DecodeString(strings.TrimRight(b, "="))
	return e == nil && f == nil && len(x) > 0 && hmac.Equal(x, y)
}
func (s *Server) mcpDecision(w http.ResponseWriter, r *http.Request) {
	if !mcpContentType(w, r, "application/json") {
		return
	}
	var in object
	if e := readSingleJSON(w, r, &in); e != nil {
		w.WriteHeader(400)
		return
	}
	params, ok := mcpAuthorizationFields(in["authorization"])
	d := asObject(in["decision"])
	if !ok || !mcpDecisionFields(d) {
		w.WriteHeader(400)
		return
	}
	issuer := mcpIssuer(r)
	client, target, description := s.mcpAuthorization(params, issuer)
	fail := func(msg string) { response(w, 400, object{"_tag": "AuthMcpApprovalError", "message": msg}) }
	if description != "" {
		fail(description)
		return
	}
	if target != "" {
		response(w, 200, object{"redirectTo": target})
		return
	}
	noStore(w)
	u := mcpRedirect(params["redirect_uri"])
	q := u.SearchParams()
	if d["_tag"] == "deny" {
		q.Set("error", "access_denied")
	} else {
		code, msg := s.approveMcpGrant(r, issuer, params, d, client)
		if msg != "" {
			fail(msg)
			return
		}
		q.Set("code", code)
	}
	if state, ok := params["state"]; ok {
		q.Set("state", state)
	}
	q.Set("iss", issuer)
	response(w, 200, object{"redirectTo": u.Href(false)})
}

func (s *Server) approveMcpGrant(r *http.Request, issuer string, params map[string]string, d object, client *mcpPublicClient) (string, string) {
	s.accessWrites.Lock()
	defer s.accessWrites.Unlock()
	level := rawString(d, "access")
	if d["_tag"] == "browser-session" {
		session, csrf := s.mcpApprover(r, params)
		if !mcpSameTag(rawString(d, "csrfToken"), csrf) || slices.ContainsFunc(accessLevelScopes(level), func(k string) bool { return !slices.Contains(session.Scopes, k) }) {
			return "", "Your session cannot approve this request. Enter a pairing code instead."
		}
	} else if msg := s.consumeMcpPairing(r, rawString(d, "code"), level, client.Peer == 1); msg != "" {
		return "", msg
	}
	var label string
	_ = json.Unmarshal(client.Name, &label)
	now := time.Now()
	if s.mcpCodes == nil {
		s.mcpCodes = map[string]mcpGrant{}
	}
	maps.DeleteFunc(s.mcpCodes, func(_ string, g mcpGrant) bool { return !g.expiry.After(now) })
	b := make([]byte, 32)
	rand.Read(b)
	code := base64.RawURLEncoding.EncodeToString(b)
	s.mcpCodes[code] = mcpGrant{params["client_id"], label, client.Peer == 1, params["redirect_uri"], params["code_challenge"], issuer + "/mcp", level, now.Add(time.Minute)}
	return code, ""
}

// Called under accessWrites. Scope and purpose checks precede consumption.
func (s *Server) consumeMcpPairing(r *http.Request, code, level string, peer bool) string {
	const unknown = "That pairing code is unknown, expired, or already used."
	const unavailable = "The code could not be checked. Try again."
	code = strings.Trim(code, jsWhitespace)
	prefix, token, has := strings.Cut(strings.ToUpper(code), "-")
	if has && len(token) == 12 && strings.Trim(token, pairAlphabet) == "" && slices.Contains(slices.Collect(maps.Values(approvalCodePrefixes)), prefix) {
		if peer {
			return "Linking needs a plain pairing code, not an app approval code."
		}
		code = prefix + "-" + token
	} else {
		code = normalizePairCredential(code)
	}
	if s.acceptDesktopToken(code) {
		return "That is not a one-time pairing code."
	}
	tx, e := s.db.BeginTx(r.Context(), nil)
	if e != nil {
		return unavailable
	}
	defer tx.Rollback()
	var id, sub, method string
	var packed []byte
	e = tx.QueryRow(`SELECT id,subject,method,scopes FROM auth_pairing_links WHERE credential=? AND consumed_at IS NULL AND revoked_at IS NULL AND expires_at>? AND proof_key_thumbprint IS NULL AND requires_connect_approval=0 AND connect_denied=0`, code, now()).Scan(&id, &sub, &method, &packed)
	if errors.Is(e, sql.ErrNoRows) {
		return unknown
	}
	if e != nil {
		return unavailable
	}
	var scopes []string
	if json.Unmarshal(packed, &scopes) != nil {
		return unavailable
	}
	if slices.ContainsFunc(accessLevelScopes(level), func(k string) bool { return !slices.Contains(scopes, k) }) {
		return "That pairing code cannot grant this access. It has not been used, so choose an access level it grants, or create a code with the standard scopes."
	}
	allowed := "mcp-approval:"
	if peer {
		allowed += "peer-link:"
	}
	if strings.HasPrefix(sub, "mcp-approval:") && sub != allowed+level {
		return unknown
	}
	if _, e = tx.Exec("UPDATE auth_pairing_links SET consumed_at=? WHERE id=?", now(), id); e != nil {
		return unavailable
	}
	if tx.Commit() != nil {
		return unavailable
	}
	if !strings.HasPrefix(sub, "mcp-approval:") {
		s.publishAccess(pairingRemoved(id))
	}
	if method != "one-time-token" {
		return "That is not a one-time pairing code."
	}
	return ""
}

func mcpContentType(w http.ResponseWriter, r *http.Request, want string) bool {
	media, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";")
	media = strings.ToLower(strings.TrimSpace(media))
	if media == want {
		return true
	}
	w.Header().Set("Content-Type", "text/plain")
	w.WriteHeader(415)
	io.WriteString(w, "Unsupported content-type: "+media)
	return false
}

var formPercent = regexp.MustCompile(`%(?:[a-fA-F0-9]{2})?`)

func mcpFormValue(v string) string {
	out, err := url.QueryUnescape(v)
	if err != nil {
		v = formPercent.ReplaceAllStringFunc(v, func(s string) string {
			if s == "%" {
				return "%25"
			}
			return s
		})
		out, _ = url.QueryUnescape(v)
	}
	return string([]rune(out))
}

func readMcpForm(w http.ResponseWriter, r *http.Request, fields ...string) bool {
	if !mcpContentType(w, r, "application/x-www-form-urlencoded") {
		return false
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		w.WriteHeader(400)
		return false
	}
	r.PostForm = make(url.Values)
	for term := range strings.SplitSeq(string(raw), "&") {
		k, v, _ := strings.Cut(term, "=")
		k = mcpFormValue(k)
		if !slices.Contains(fields, k) {
			continue
		}
		if r.PostForm.Has(k) {
			w.WriteHeader(400)
			return false
		}
		r.PostForm.Set(k, mcpFormValue(v))
	}
	return true
}

func (s *Server) mcpExchange(w http.ResponseWriter, r *http.Request) {
	if !readMcpForm(w, r, "grant_type", "code", "redirect_uri", "client_id", "code_verifier", "resource") {
		return
	}
	noStore(w)
	fail := func(code, msg string) { response(w, 400, object{"error": code, "error_description": msg}) }
	f := r.PostForm
	if f.Get("grant_type") != "authorization_code" {
		fail("unsupported_grant_type", "Only authorization_code is supported.")
		return
	}
	code, redirect, client, verifier := f.Get("code"), f.Get("redirect_uri"), f.Get("client_id"), f.Get("code_verifier")
	if code == "" || redirect == "" || client == "" || verifier == "" {
		fail("invalid_request", "code, redirect_uri, client_id and code_verifier are required.")
		return
	}
	if s.mcpClient(client) == nil {
		fail("invalid_client", "The client is unknown.")
		return
	}
	s.accessWrites.Lock()
	defer s.accessWrites.Unlock()
	p, ok := s.mcpCodes[code]
	delete(s.mcpCodes, code)
	now := time.Now()
	resource := mcpIssuer(r) + "/mcp"
	hash := sha256.Sum256([]byte(verifier))
	if !ok || !p.expiry.After(now) || p.client != client || p.redirect != redirect || p.resource != resource || f.Has("resource") && !matchesMcpResource(f.Get("resource"), resource) || !mcpVerifier.MatchString(verifier) || !mcpSameTag(p.challenge, base64.RawURLEncoding.EncodeToString(hash[:])) {
		fail("invalid_grant", mcpInvalidCode)
		return
	}
	c, err := s.issueMcpSession(r.Context(), p.label, p.level, p.peer, requestClient(r), now)
	if err != nil {
		fail("invalid_grant", "The session could not be issued.")
		return
	}
	s.publishSessionState(c.ID, false)
	response(w, 200, object{"access_token": signed(s.key, c), "token_type": "Bearer", "expires_in": (c.Expires - c.Issued) / 1000, "scope": strings.Join(c.Scopes, " ")})
}

func (s *Server) issueMcpSession(ctx context.Context, label, level string, peer bool, meta cliClient, now time.Time) (claims, error) {
	c := claims{Version: 1, Kind: "session", ID: uuid.NewString(), Subject: "mcp-client", Scopes: accessLevelScopes(level), Method: "bearer-access-token", Issued: now.UnixMilli(), Expires: now.Add(30 * 24 * time.Hour).UnixMilli()}
	if level != "read-only" {
		c.Ceiling = level
	}
	if peer {
		c.Peer = 1
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO auth_sessions(session_id,subject,scopes,method,client_label,client_device_type,client_ip_address,client_user_agent,client_os,client_browser,issued_at,expires_at)
	VALUES(?,?,?,?,?,'bot',NULLIF(?,''),NULLIF(?,''),NULLIF(?,''),NULLIF(?,''),?,?)`, c.ID, c.Subject, jsonValue(c.Scopes), c.Method, label, meta.IP, meta.UserAgent, meta.OS, meta.Browser, iso(now), iso(time.UnixMilli(c.Expires)))
	return c, err
}

func (s *Server) mcpRevoke(w http.ResponseWriter, r *http.Request) {
	if !readMcpForm(w, r, "token", "token_type_hint") {
		return
	}
	noStore(w)
	c, ok := decodeSignedClaims(s.key, r.PostForm.Get("token"))
	if ok && c.Kind == "session" && c.Subject == "mcp-client" && c.Method == "bearer-access-token" && (c.Expires > time.Now().UnixMilli() || c.Peer == 1) {
		var active bool
		e := s.db.QueryRowContext(r.Context(), "SELECT EXISTS(SELECT 1 FROM auth_sessions WHERE session_id=? AND subject=? AND method=? AND expires_at>? AND revoked_at IS NULL)", c.ID, c.Subject, c.Method, now()).Scan(&active)
		if e == nil && active {
			_, e = s.revokeClientSession(r.Context(), "", c.ID)
		}
		if e != nil {
			w.WriteHeader(500)
			return
		}
	}
	w.WriteHeader(200)
}
