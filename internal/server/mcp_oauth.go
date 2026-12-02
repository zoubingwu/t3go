package server

import (
	"crypto/hmac"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"unicode/utf16"

	weburl "github.com/nationallibraryofnorway/whatwg-url/url"
)

//go:embed mcp_oauth_error.html
var mcpErrorHTML string
var mcpErrorPage = template.Must(template.New("sign-in").Parse(mcpErrorHTML))
var mcpChallenge = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

const resourceDiscovery = "/.well-known/oauth-protected-resource"
const issuerDiscovery = "/.well-known/oauth-authorization-server"

func publicMcpOAuthRoute(path string) bool {
	switch path {
	case resourceDiscovery, resourceDiscovery + "/mcp", issuerDiscovery, "/oauth/mcp/register", "/oauth/mcp/authorize", "/oauth/mcp/approval", "/oauth/mcp/decision", "/oauth/mcp/token", "/oauth/mcp/revoke":
		return true
	}
	return false
}

func mcpRequestOrigin(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	if u, e := weburl.Parse(scheme + "://" + r.Host); e == nil && u.Host() != "" {
		return u.Protocol() + "//" + u.Host()
	}
	return ""
}

func mcpIssuer(r *http.Request) string {
	if origin := mcpRequestOrigin(r); origin != "" {
		return origin
	}
	return "http://localhost"
}

func mcpMetadata(w http.ResponseWriter, r *http.Request) {
	issuer := mcpIssuer(r)
	scopes := []string{"orchestration:read", "orchestration:operate"}
	if r.URL.Path == issuerDiscovery {
		response(w, 200, object{"issuer": issuer, "authorization_endpoint": issuer + "/oauth/mcp/authorize", "token_endpoint": issuer + "/oauth/mcp/token", "registration_endpoint": issuer + "/oauth/mcp/register", "revocation_endpoint": issuer + "/oauth/mcp/revoke", "response_types_supported": []string{"code"}, "grant_types_supported": []string{"authorization_code"}, "code_challenge_methods_supported": []string{"S256"}, "token_endpoint_auth_methods_supported": []string{"none"}, "scopes_supported": scopes, "authorization_response_iss_parameter_supported": true})
		return
	}
	response(w, 200, object{"resource": issuer + "/mcp", "authorization_servers": []string{issuer}, "scopes_supported": scopes, "bearer_methods_supported": []string{"header"}, "resource_name": "T3 Code"})
}

type mcpPublicClient struct {
	Version   int             `json:"v"`
	Name      json.RawMessage `json:"n"`
	Redirects []string        `json:"r"`
	Peer      int             `json:"p,omitempty"`
}

func mcpRedirect(raw string) *weburl.Url {
	if len(unitsOf(raw)) > 512 || strings.Contains(raw, "#") {
		return nil
	}
	u, err := weburl.Parse(raw)
	if err != nil || u.Username() != "" || u.Password() != "" {
		return nil
	}
	if u.Protocol() == "https:" {
		return u
	}
	if u.Protocol() == "http:" {
		switch u.Hostname() {
		case "localhost", "127.0.0.1", "[::1]":
			return u
		}
	}
	return nil
}

func mcpRegistrationName(name string) json.RawMessage {
	name = strings.Trim(name, jsWhitespace)
	if name == "" {
		name = "MCP client"
	}
	prefix := utf16Prefix(name, 100)
	encoded := jsJSON(prefix)
	if len(prefix) < len(name) && len(unitsOf(prefix)) == 99 {
		// JavaScript slice can keep the first half of a surrogate pair.
		next := []rune(name[len(prefix):])[0]
		high, _ := utf16.EncodeRune(next)
		encoded = fmt.Sprintf(`%s\u%04x"`, strings.TrimSuffix(encoded, `"`), high)
	}
	return json.RawMessage(encoded)
}

func mcpTag(key []byte, domain, body string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(domain + "." + body))
	return mac.Sum(nil)
}
func (s *Server) mcpClient(id string) *mcpPublicClient {
	body, sig, ok := strings.Cut(id, ".")
	tag, err := base64.RawURLEncoding.DecodeString(sig)
	if !ok || err != nil || !hmac.Equal(tag, mcpTag(s.mcpKey, "mcp-client-id", body)) {
		return nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(body)
	var c mcpPublicClient
	if err != nil || json.Unmarshal(raw, &c) != nil || c.Version != 1 || len(c.Name) == 0 || c.Name[0] != '"' || c.Redirects == nil || (c.Peer != 0 && c.Peer != 1) {
		return nil
	}
	return &c
}

func (s *Server) mcpRegister(w http.ResponseWriter, r *http.Request) {
	fail := func(code, msg string) { response(w, 400, object{"error": code, "error_description": msg}) }
	invalid := func(msg string) { fail("invalid_client_metadata", "Invalid client metadata: "+msg) }
	var input any
	if err := readSingleJSON(w, r, &input); err != nil {
		invalid("Expected a valid JSON string")
		return
	}
	m := asObject(input)
	if m == nil {
		invalid("Expected object")
		return
	}
	var uris []string
	for _, key := range []string{"client_name", "software_id", "redirect_uris", "token_endpoint_auth_method"} {
		val, ok := m[key]
		if !ok {
			continue
		}
		if key != "redirect_uris" {
			if _, ok := val.(string); !ok {
				invalid("Expected string\n  at [\"" + key + "\"]")
				return
			}
			continue
		}
		items, ok := val.([]any)
		if !ok {
			invalid("Expected array\n  at [\"redirect_uris\"]")
			return
		}
		for i, item := range items {
			v, ok := item.(string)
			if !ok {
				invalid(fmt.Sprintf("Expected string\n  at [\"redirect_uris\"][%d]", i))
				return
			}
			uris = append(uris, v)
		}
	}
	if len(uris) == 0 || len(uris) > 10 {
		fail("invalid_redirect_uri", "Register between 1 and 10 redirect URIs.")
		return
	}
	for _, uri := range uris {
		if mcpRedirect(uri) == nil {
			fail("invalid_redirect_uri", "Redirect URIs must be https, or http on localhost, 127.0.0.1 or [::1].")
			return
		}
	}
	c := mcpPublicClient{Version: 1, Name: mcpRegistrationName(rawString(m, "client_name")), Redirects: uris}
	if m["software_id"] == "t3code-peer-link" {
		settings, err := readSettingsData(s.settingsPath())
		if err != nil || settings["linkedEnvironmentsEnabled"] != true {
			fail("invalid_client_metadata", `Linked environments is off on that machine. Turn it on in its Settings → Labs, or without a desktop, set "linkedEnvironmentsEnabled": true in userdata/settings.json in its T3 home (~/.t3 by default).`)
			return
		}
		c.Peer = 1
	}
	body := base64.RawURLEncoding.EncodeToString([]byte(jsJSON(c)))
	id := body + "." + base64.RawURLEncoding.EncodeToString(mcpTag(s.mcpKey, "mcp-client-id", body))
	if len(uris) > 5 && len(id) > 10240 {
		fail("invalid_redirect_uri", "Redirect URIs are too long to fit in an authorization request.")
		return
	}
	noStore(w)
	response(w, 201, object{"client_id": id, "client_name": c.Name, "redirect_uris": uris, "grant_types": []string{"authorization_code"}, "response_types": []string{"code"}, "token_endpoint_auth_method": "none"})
}

func (c *mcpPublicClient) matchesRedirect(u *weburl.Url) bool {
	if u == nil {
		return false
	}
	for _, raw := range c.Redirects {
		v := mcpRedirect(raw)
		if v == nil || v.Protocol() != u.Protocol() {
			continue
		}
		if v.Href(false) == u.Href(false) || u.Protocol() == "http:" && u.Hostname() == v.Hostname() && u.Pathname() == v.Pathname() && u.Search() == v.Search() {
			return true
		}
	}
	return false
}

func (s *Server) mcpAuthorize(w http.ResponseWriter, r *http.Request) {
	issuer := mcpIssuer(r)
	request, err := weburl.ParseRef(issuer, r.URL.RequestURI())
	if err != nil {
		w.WriteHeader(400)
		return
	}
	params := map[string]string{}
	request.SearchParams().Iterate(func(p *weburl.NameValuePair) { params[p.Name] = p.Value })
	_, target, description := s.mcpAuthorization(params, issuer)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if description != "" {
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(400)
		_ = mcpErrorPage.Execute(w, description)
		return
	}
	if target == "" {
		target = "/connect-agent" + request.Search()
	}
	w.Header().Set("Location", target)
	w.WriteHeader(http.StatusFound)
}

func (s *Server) mcpAuthorization(params map[string]string, issuer string) (client *mcpPublicClient, target, description string) {
	client = s.mcpClient(params["client_id"])
	if client == nil {
		return nil, "", "This sign-in link names an unknown app. Start the sign-in again from it."
	}
	redirect := mcpRedirect(params["redirect_uri"])
	if !client.matchesRedirect(redirect) {
		return nil, "", "This sign-in link sends you to an address the app did not register."
	}
	code := ""
	switch {
	case params["response_type"] != "code":
		code, description = "unsupported_response_type", "Only response_type=code is supported."
	case params["code_challenge_method"] != "S256" || !mcpChallenge.MatchString(params["code_challenge"]):
		code, description = "invalid_request", "PKCE with code_challenge_method=S256 is required."
	default:
		if raw, ok := params["resource"]; ok {
			if !matchesMcpResource(raw, issuer+"/mcp") {
				code, description = "invalid_target", "This server only issues tokens for "+issuer+"/mcp."
			}
		}
	}
	if code != "" {
		p := redirect.SearchParams()
		p.Set("error", code)
		p.Set("error_description", description)
		if state, ok := params["state"]; ok {
			p.Set("state", state)
		}
		p.Set("iss", issuer)
		return nil, redirect.Href(false), ""
	}
	return client, "", ""
}

func mcpAuthorizationFields(raw any) (map[string]string, bool) {
	p := asObject(raw)
	if p == nil {
		return nil, false
	}
	params := make(map[string]string)
	for _, key := range []string{"response_type", "client_id", "redirect_uri", "code_challenge", "code_challenge_method", "state", "resource"} {
		if v, ok := p[key]; ok {
			value, ok := v.(string)
			if !ok {
				return nil, false
			}
			params[key] = value
		}
	}
	return params, true
}

func (s *Server) mcpApprover(r *http.Request, params map[string]string) (claims, string) {
	session, ok := s.authenticate(r, false)
	if !ok || !slices.Contains(session.Scopes, "access:write") || !slices.Contains(session.Scopes, "orchestration:read") {
		return claims{}, ""
	}
	token := mcpTag(s.mcpKey, "mcp-csrf", jsJSON([]string{session.ID, params["client_id"], params["redirect_uri"], params["code_challenge"]}))
	return session, base64.RawURLEncoding.EncodeToString(token)
}
func (s *Server) mcpApproval(w http.ResponseWriter, r *http.Request) {
	if !mcpContentType(w, r, "application/json") {
		return
	}
	var raw any
	if err := readSingleJSON(w, r, &raw); err != nil {
		w.WriteHeader(400)
		return
	}
	params, ok := mcpAuthorizationFields(raw)
	if !ok {
		w.WriteHeader(400)
		return
	}
	issuer := mcpIssuer(r)
	client, target, description := s.mcpAuthorization(params, issuer)
	if description != "" {
		response(w, 400, object{"_tag": "AuthMcpApprovalError", "message": description})
		return
	}
	if target != "" {
		response(w, 200, object{"redirectTo": target})
		return
	}
	redirect := mcpRedirect(params["redirect_uri"])
	result := object{"clientName": client.Name, "redirectHost": redirect.Host(), "environmentHost": strings.TrimPrefix(strings.TrimPrefix(issuer, "https://"), "http://")}
	if s.policy != nil {
		if limit := rawString(asObject(s.policy.data["limits"]), "maxRuntimeMode"); limit != "" {
			result["runtimeModeCeiling"] = object{"organization": s.policy.data["organization"], "maxRuntimeMode": limit}
		}
	}
	if session, token := s.mcpApprover(r, params); token != "" {
		result["csrfToken"] = token
		var levels []string
		for _, level := range []string{"read-only", "approval-required", "auto-accept-edits", "auto", "full-access"} {
			if !slices.ContainsFunc(accessLevelScopes(level), func(scope string) bool { return !slices.Contains(session.Scopes, scope) }) {
				levels = append(levels, level)
			}
		}
		result["oneClickAccess"] = levels
	}
	noStore(w)
	response(w, 200, result)
}

func matchesMcpResource(raw, resource string) bool {
	u, e := weburl.Parse(raw)
	return e == nil && !strings.Contains(raw, "#") && u.Protocol()+"//"+u.Host()+strings.TrimRight(u.Pathname(), "/") == resource
}
