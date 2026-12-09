package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

type gatewayLogin struct {
	sync.Mutex
	attempt *gatewayAttempt
	unsaved object
}
type gatewayAttempt struct {
	state, verifier, redirect string
	grant                     object
	started                   time.Time
}
type gatewayService struct {
	name, summary, unavailable string
	tr                         object
}

const gatewayBodyLimit = 256 * 1024

var noGatewayRedirect = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
var oauthErrorCode = regexp.MustCompile(`^[a-zA-Z_]{1,64}$`)
var resourceChallenge = regexp.MustCompile(`(?i)resource_metadata="([^"]+)"`)

func gatewayURL(raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil {
		return nil
	}
	host := strings.ToLower(u.Hostname())
	if u.Scheme == "https" || u.Scheme == "http" && (host == "localhost" || strings.HasSuffix(host, ".localhost") || net.ParseIP(host).IsLoopback()) {
		return u
	}
	return nil
}
func gatewayOrigin(u *url.URL) string    { return u.Scheme + "://" + u.Host }
func (g gatewayService) address() string { return rawString(g.tr, "url") }
func (g gatewayService) slot() string {
	sum := sha256.Sum256([]byte(g.name + "\x00" + g.address()))
	return "mcp-client-oauth-" + hex.EncodeToString(sum[:16])
}
func (g gatewayService) fail(detail string) error {
	return &rpcFailure{object{"_tag": "ProviderMcpSignInError", "server": g.name, "detail": detail}}
}
func (g gatewayService) trustGrant(grant object) bool {
	issuer := gatewayURL(rawString(grant, "issuer"))
	endpoint := gatewayURL(rawString(grant, "tokenEndpoint"))
	resource := gatewayURL(g.address())
	if issuer == nil || endpoint == nil || resource == nil || grant["url"] != g.address() {
		return false
	}
	oauth := asObject(g.tr["oauth"])
	configured := rawString(oauth, "clientId")
	if (configured != "") != (grant["configuredClient"] == true) || configured != "" && grant["clientId"] != configured {
		return false
	}
	secret := rawString(asObject(oauth["clientSecret"]), "value")
	if pin := rawString(oauth, "issuer"); pin != "" {
		if strings.TrimRight(pin, "/") != strings.TrimRight(issuer.String(), "/") {
			return false
		}
	} else if secret != "" && gatewayOrigin(resource) != gatewayOrigin(issuer) {
		return false
	}
	if pin := rawString(oauth, "tokenEndpoint"); pin != "" {
		p := gatewayURL(pin)
		return p != nil && p.String() == endpoint.String()
	}
	return secret == "" || gatewayOrigin(issuer) == gatewayOrigin(endpoint)
}

func gatewayJSON(ctx context.Context, method, address, content string, body io.Reader, basicID, basicSecret string) (object, http.Header, int, error) {
	if gatewayURL(address) == nil {
		return nil, nil, 0, fmt.Errorf("invalid credential destination")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, address, body)
	if err != nil {
		return nil, nil, 0, err
	}
	if content != "" {
		req.Header.Set("Content-Type", content)
	}
	if basicID != "" {
		req.SetBasicAuth(url.QueryEscape(basicID), url.QueryEscape(basicSecret))
	}
	resp, err := noGatewayRedirect.Do(req)
	if err != nil {
		return nil, nil, 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, gatewayBodyLimit+1))
	if err != nil || len(data) > gatewayBodyLimit {
		return nil, resp.Header, resp.StatusCode, fmt.Errorf("invalid response size")
	}
	var obj object
	_ = json.Unmarshal(data, &obj)
	return obj, resp.Header, resp.StatusCode, nil
}
func gatewayMetadata(ctx context.Context, address string) object {
	v, _, code, _ := gatewayJSON(ctx, "GET", address, "", nil, "", "")
	if code != 200 {
		return nil
	}
	return v
}

type gatewayDiscovery struct {
	issuer, authorization, token, register string
	scopes                                 []string
	basic                                  bool
}

func stringValues(v any) []string {
	var out []string
	values, _ := v.([]any)
	for _, a := range values {
		if s, ok := a.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
func discoverGateway(ctx context.Context, address string) (gatewayDiscovery, bool) {
	var d gatewayDiscovery
	r := gatewayURL(address)
	if r == nil {
		return d, false
	}
	origin := gatewayOrigin(r)
	base := origin + "/.well-known/oauth-protected-resource"
	resource := gatewayMetadata(ctx, base+strings.TrimSuffix(r.EscapedPath(), "/"))
	if resource == nil && r.Path != "" && r.Path != "/" {
		resource = gatewayMetadata(ctx, base)
	}
	if resource == nil {
		_, h, status, _ := gatewayJSON(ctx, "GET", address, "", nil, "", "")
		if m := resourceChallenge.FindStringSubmatch(h.Get("WWW-Authenticate")); status == 401 && m != nil {
			if u := gatewayURL(m[1]); u != nil && gatewayOrigin(u) == origin {
				resource = gatewayMetadata(ctx, u.String())
			}
		}
	}
	if named := rawString(resource, "resource"); named != "" && strings.TrimSuffix(named, "/") != strings.TrimSuffix(address, "/") {
		return d, false
	}
	issuer := origin
	if servers := stringValues(resource["authorization_servers"]); len(servers) > 0 {
		issuer = servers[0]
	}
	u := gatewayURL(issuer)
	if u == nil {
		return d, false
	}
	base = gatewayOrigin(u)
	path := strings.TrimSuffix(u.EscapedPath(), "/")
	for _, meta := range []string{base + "/.well-known/oauth-authorization-server" + path, base + "/.well-known/openid-configuration" + path, base + path + "/.well-known/openid-configuration"} {
		v := gatewayMetadata(ctx, meta)
		if v == nil {
			continue
		}
		if strings.TrimSuffix(rawString(v, "issuer"), "/") != strings.TrimSuffix(issuer, "/") {
			return d, false
		}
		d = gatewayDiscovery{issuer: issuer, authorization: rawString(v, "authorization_endpoint"), token: rawString(v, "token_endpoint"), register: rawString(v, "registration_endpoint"), scopes: stringValues(resource["scopes_supported"])}
		methods := stringValues(v["token_endpoint_auth_methods_supported"])
		d.basic = len(methods) == 0 || slices.Contains(methods, "client_secret_basic") && !slices.Contains(methods, "client_secret_post")
		return d, gatewayURL(d.authorization) != nil && gatewayURL(d.token) != nil
	}
	return d, false
}
func (s *Server) gatewayServices() (map[string]gatewayService, bool, error) {
	cfg, err := s.settings()
	if err != nil {
		return nil, false, err
	}
	rows, _, err := s.agentToolSettings(nil)
	if err != nil {
		return nil, false, err
	}
	enabled := cfg["mcpGatewayEnabled"] == true
	out := map[string]gatewayService{}
	for name, v := range rows {
		entry := asObject(v)
		raw := asObject(entry["transport"])
		tr, ok := expandMcpTransport(raw)
		if !ok {
			tr = raw
		}
		g := gatewayService{name: name, tr: tr, summary: rawString(raw, "url")}
		switch {
		case raw["type"] != "http":
			g.unavailable = "runs-locally"
			g.summary = strings.Join(append([]string{rawString(raw, "command")}, stringValues(raw["args"])...), " ")
		case entry["enabled"] != true:
			g.unavailable = "turned-off"
		case gatewayURL(g.address()) == nil:
			g.unavailable = "insecure-address"
		case !enabled:
			g.unavailable = "labs-off"
		}
		out[name] = g
	}
	return out, enabled, nil
}
func (s *Server) gatewayLock(g gatewayService) *gatewayLogin {
	v, _ := s.gatewayLogins.LoadOrStore(g.slot(), &gatewayLogin{})
	return v.(*gatewayLogin)
}
func (s *Server) heldGatewayGrant(g gatewayService, l *gatewayLogin) object {
	grant := l.unsaved
	if grant == nil {
		raw, err := s.readSlot(g.slot())
		if err != nil || json.Unmarshal(raw, &grant) != nil {
			return nil
		}
	}
	if !g.trustGrant(grant) {
		return nil
	}
	return grant
}
func gatewayRandom(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}
func (s *Server) gatewayStart(ctx context.Context, g gatewayService, l *gatewayLogin) (object, error) {
	d, ok := discoverGateway(ctx, g.address())
	if !ok {
		return nil, g.fail(g.name + " doesn't offer an OAuth sign-in.")
	}
	oauth := asObject(g.tr["oauth"])
	client := rawString(oauth, "clientId")
	grant := object{"clientId": client, "issuer": d.issuer, "resource": g.address(), "url": g.address(), "tokenEndpoint": d.token}
	if client != "" {
		grant["configuredClient"] = true
	}
	if d.basic {
		grant["basicAuth"] = true
	}
	if !g.trustGrant(grant) {
		return nil, g.fail(g.name + " sends its sign-in to a server it doesn't trust. Set its OAuth issuer and token endpoint to trust them.")
	}
	port, err := rand.Int(rand.Reader, big.NewInt(40000))
	if err != nil {
		return nil, err
	}
	a := &gatewayAttempt{state: gatewayRandom(16), verifier: gatewayRandom(32), redirect: fmt.Sprintf("http://127.0.0.1:%d/callback", 20000+port.Int64()), grant: grant, started: time.Now()}
	if client == "" {
		if gatewayURL(d.register) == nil {
			return nil, g.fail(g.name + " needs a client you register with it. Add its client ID (and secret) to the server.")
		}
		registration := object{"client_name": "T3 Code", "redirect_uris": []string{a.redirect}, "grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"}, "token_endpoint_auth_method": "none"}
		b, _ := json.Marshal(registration)
		v, _, code, e := gatewayJSON(ctx, "POST", d.register, "application/json", bytes.NewReader(b), "", "")
		if e != nil {
			return nil, g.fail("Couldn't reach " + g.name + "'s sign-in server.")
		}
		client = rawString(v, "client_id")
		if code < 200 || code >= 300 || client == "" {
			return nil, g.fail(g.name + " didn't register T3 Code as a client.")
		}
		grant["clientId"] = client
		if secret := rawString(v, "client_secret"); secret != "" {
			grant["issuedClientSecret"] = secret
		}
	}
	digest := sha256.Sum256([]byte(a.verifier))
	u := gatewayURL(d.authorization)
	q := u.Query()
	for k, v := range map[string]string{"response_type": "code", "client_id": client, "redirect_uri": a.redirect, "state": a.state, "code_challenge": base64.RawURLEncoding.EncodeToString(digest[:]), "code_challenge_method": "S256", "resource": g.address()} {
		q.Set(k, v)
	}
	if len(d.scopes) > 0 {
		q.Set("scope", strings.Join(d.scopes, " "))
	}
	if u.Hostname() == "google.com" || strings.HasSuffix(u.Hostname(), ".google.com") {
		q.Set("access_type", "offline")
		q.Set("prompt", "consent")
	}
	u.RawQuery = q.Encode()
	l.attempt = a
	return object{"authorizationUrl": u.String()}, nil
}

func (s *Server) gatewayExchange(ctx context.Context, g gatewayService, l *gatewayLogin, grant object, form url.Values) (object, error) {
	if !g.trustGrant(grant) {
		return nil, g.fail("Start the sign-in to " + g.name + " again.")
	}
	id := rawString(grant, "clientId")
	secret := rawString(grant, "issuedClientSecret")
	if grant["configuredClient"] == true {
		secret = rawString(asObject(asObject(g.tr["oauth"])["clientSecret"]), "value")
	}
	var basicID string
	if secret != "" && grant["basicAuth"] == true {
		basicID = id
	} else {
		form.Set("client_id", id)
		if secret != "" {
			form.Set("client_secret", secret)
		}
		secret = ""
	}
	form.Set("resource", g.address())
	v, _, status, err := gatewayJSON(ctx, "POST", rawString(grant, "tokenEndpoint"), "application/x-www-form-urlencoded", strings.NewReader(form.Encode()), basicID, secret)
	if err != nil {
		return nil, g.fail("Couldn't reach " + g.name + "'s sign-in server.")
	}
	token := rawString(v, "access_token")
	if token == "" || status < 200 || status >= 300 {
		code := rawString(v, "error")
		if code == "invalid_client" {
			return nil, g.fail(g.name + " didn't accept the client. Check its client ID and secret.")
		}
		if code == "invalid_grant" && form.Get("grant_type") == "refresh_token" {
			l.unsaved = nil
			if err := s.setSlot(g.slot(), nil); err != nil {
				return nil, err
			}
		}
		if !oauthErrorCode.MatchString(code) {
			code = ""
		}
		if code != "" {
			code = " (" + code + ")"
		}
		return nil, g.fail(g.name + " didn't accept the sign-in" + code + ". Start again.")
	}
	out := maps.Clone(grant)
	out["accessToken"] = token
	delete(out, "expiresAt")
	if sec, ok := v["expires_in"].(float64); ok {
		out["expiresAt"] = float64(time.Now().UnixMilli()) + sec*1000
	}
	if refresh := rawString(v, "refresh_token"); refresh != "" {
		out["refreshToken"] = refresh
	}
	data, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	l.unsaved = out
	if err = s.setSlot(g.slot(), data); err != nil {
		return nil, err
	}
	l.unsaved = nil
	return out, nil
}

func (s *Server) gatewayAccess(ctx context.Context, g gatewayService, refused string) (string, error) {
	l := s.gatewayLock(g)
	l.Lock()
	defer l.Unlock()
	v := s.heldGatewayGrant(g, l)
	if v == nil {
		return "", nil
	}
	if l.unsaved != nil {
		data, err := json.Marshal(l.unsaved)
		if err != nil {
			return "", err
		}
		if err = s.setSlot(g.slot(), data); err != nil {
			return "", err
		}
		l.unsaved = nil
	}
	tok := rawString(v, "accessToken")
	expires, _ := v["expiresAt"].(float64)
	if tok != "" && tok != refused && (expires == 0 || expires > float64(time.Now().Add(time.Minute).UnixMilli())) {
		return tok, nil
	}
	refresh := rawString(v, "refreshToken")
	if refresh == "" {
		return "", nil
	}
	next, err := s.gatewayExchange(ctx, g, l, v, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}})
	return rawString(next, "accessToken"), err
}
func (s *Server) gatewayComplete(ctx context.Context, g gatewayService, l *gatewayLogin, callback string) (object, error) {
	a := l.attempt
	if a == nil || time.Since(a.started) > 10*time.Minute || !g.trustGrant(a.grant) {
		l.attempt = nil
		return nil, g.fail("Start the sign-in to " + g.name + " again.")
	}
	if !strings.Contains(callback, "://") {
		callback = "http://" + callback
	}
	u := gatewayURL(callback)
	if u == nil || gatewayOrigin(u)+u.EscapedPath() != a.redirect || u.Query().Get("state") != a.state {
		return nil, g.fail("That address isn't from this sign-in. Paste the address your browser went to after you approved.")
	}
	code := u.Query().Get("code")
	if code == "" {
		if u.Query().Get("error") == "access_denied" {
			return nil, g.fail("The sign-in to " + g.name + " was declined.")
		}
		return nil, g.fail(g.name + " didn't finish the sign-in. Start again.")
	}
	_, err := s.gatewayExchange(ctx, g, l, a.grant, url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {a.redirect}, "code_verifier": {a.verifier}})
	if err != nil {
		return nil, err
	}
	l.attempt = nil
	return object{"signedInAt": now()}, nil
}
func (s *Server) gatewayItem(ctx context.Context, g gatewayService) object {
	row := object{"name": g.name, "summary": g.summary, "signIn": "no-sign-in"}
	if g.unavailable != "" {
		row["unavailable"] = g.unavailable
	}
	if g.unavailable == "runs-locally" || g.unavailable == "insecure-address" {
		return row
	}
	l := s.gatewayLock(g)
	l.Lock()
	v := s.heldGatewayGrant(g, l)
	l.Unlock()
	expires, _ := v["expiresAt"].(float64)
	if v != nil && (expires == 0 || expires > float64(time.Now().UnixMilli()) || rawString(v, "refreshToken") != "") {
		row["signIn"] = "signed-in"
		return row
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if _, ok := discoverGateway(ctx, g.address()); ok {
		row["signIn"] = "signed-out"
	} else if _, _, status, _ := gatewayJSON(ctx, "GET", g.address(), "", nil, "", ""); status == 0 {
		row["signIn"] = "unreachable"
	}
	return row
}
func (s *Server) gatewayAction(ctx context.Context, method string, input object) (any, error) {
	servers, enabled, err := s.gatewayServices()
	if err != nil {
		return nil, err
	}
	if method == "mcpGateway.servers" || method == "mcpGateway.serverIcons" {
		names := slices.Sorted(maps.Keys(servers))
		rows := make([]object, len(names))
		var wg sync.WaitGroup
		slots := make(chan struct{}, 4)
		for i, name := range names {
			select {
			case <-ctx.Done():
				wg.Wait()
				return nil, ctx.Err()
			case slots <- struct{}{}:
			}
			wg.Go(func() {
				defer func() { <-slots }()
				if method == "mcpGateway.servers" {
					rows[i] = s.gatewayItem(ctx, servers[name])
				} else {
					rows[i] = object{"name": name}
				}
				if icon := s.gatewayIcon(ctx, servers[name]); icon != "" {
					rows[i]["icon"] = icon
				}
			})
		}
		wg.Wait()
		if method == "mcpGateway.serverIcons" {
			icons := object{}
			for _, r := range rows {
				if icon := r["icon"]; icon != nil {
					icons[rawString(r, "name")] = icon
				}
			}
			return object{"icons": icons}, nil
		}
		return object{"enabled": enabled, "servers": rows}, nil
	}
	name := rawString(input, "server")
	g, ok := servers[name]
	if !ok {
		return nil, (gatewayService{name: name}).fail(name + " isn't one of this environment's servers.")
	}
	l := s.gatewayLock(g)
	l.Lock()
	defer l.Unlock()
	if method == "mcpGateway.signOut" {
		l.attempt = nil
		l.unsaved = nil
		err := s.setSlot(g.slot(), nil)
		s.mcpThreads.endGateway("", g.name)
		return nil, err
	}
	switch g.unavailable {
	case "labs-off":
		return nil, g.fail("Turn on Labs → MCP gateway to sign servers in here.")
	case "":
	default:
		return nil, g.fail("T3 Code can't sign " + name + " in for the gateway.")
	}
	if method == "mcpGateway.signIn.start" {
		return s.gatewayStart(ctx, g, l)
	}
	return s.gatewayComplete(ctx, g, l, rawString(input, "callbackUrl"))
}
