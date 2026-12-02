package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/golang-jwt/jwt/v5"
)

const chatIssuer = "https://auth.openai.com"
const chatResource = "https://api.openai.com/v1"
const chatScope = "openid profile email offline_access resource.invoke chatgpt.tokens.use.direct"

type chatDiscovery struct {
	Issuer    string `json:"issuer"`
	Authorize string `json:"authorization_endpoint"`
	Token     string `json:"token_endpoint"`
	Keys      string `json:"jwks_uri"`
	Revoke    string `json:"revocation_endpoint"`
}

var chatHTTP = &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func chatRequest(ctx context.Context, endpoint string, form url.Values, dst any) (int, error) {
	var body io.Reader
	method := "GET"
	if form != nil {
		method = "POST"
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return 0, err
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req.Header.Set("Accept", "application/json")
	res, err := chatHTTP.Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	if dst != nil {
		err = json.NewDecoder(io.LimitReader(res.Body, 2<<20)).Decode(dst)
	}
	return res.StatusCode, err
}

func chatDiscover(ctx context.Context) (chatDiscovery, error) {
	var d chatDiscovery
	code, err := chatRequest(ctx, chatIssuer+"/.well-known/openid-configuration", nil, &d)
	if err != nil || code != 200 {
		return d, errors.New("Could not reach ChatGPT sign-in. Try again.")
	}
	endpoints := []string{d.Authorize, d.Token, d.Keys}
	if d.Revoke != "" {
		endpoints = append(endpoints, d.Revoke)
	}
	for _, raw := range endpoints {
		u, err := url.Parse(raw)
		if d.Issuer != chatIssuer || err != nil || u.Scheme != "https" || u.Host != "auth.openai.com" || u.User != nil {
			return d, errors.New("ChatGPT sign-in configuration could not be verified.")
		}
	}
	return d, nil
}

func chatRandom(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func chatAuthorization(d chatDiscovery, profile, session object, redirect, state, nonce, verifier, host string) string {
	challenge := sha256.Sum256([]byte(verifier))
	q := url.Values{"response_type": {"code"}, "ext_agent_host_id": {"urn:uuid:" + host}, "redirect_uri": {redirect}, "scope": {chatScope}, "resource": {chatResource}, "state": {state}, "nonce": {nonce}, "code_challenge_method": {"S256"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(challenge[:])}}
	if profile == nil || strings.Contains(str(profile, "redirectUri"), "//localhost:") {
		q.Set("client_id", "dynamic_agent_client")
		q.Set("agent_name_hint", "T3 Code")
	} else {
		q.Set("client_id", str(profile, "clientId"))
		if email := str(profile, "email"); email != "" {
			q.Set("login_hint", email)
		}
		if hint := str(session, "idToken"); hint != "" {
			q.Set("id_token_hint", hint)
		}
		if profile["sharingEnabled"] == false || session != nil && !slices.Contains(arrayField(session, "scopes"), any("chatgpt.tokens.use.direct")) {
			q.Set("prompt", "consent")
		}
	}
	u, _ := url.Parse(d.Authorize)
	u.RawQuery = q.Encode()
	return u.String()
}

var chatClientID = regexp.MustCompile(`^oaiapp_[a-zA-Z0-9_-]+$`)

func chatCallback(raw, redirect, state string) (url.Values, bool) {
	raw = strings.TrimSpace(raw)
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	want, _ := url.Parse(redirect)
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Fragment != "" || u.Scheme != want.Scheme || u.Host != want.Host || u.EscapedPath() != want.EscapedPath() {
		return nil, false
	}
	q := u.Query()
	if len(q["state"]) != 1 || q.Get("state") != state || len(q["client_id"]) > 1 || q.Has("client_id") && !chatClientID.MatchString(q.Get("client_id")) {
		return nil, false
	}
	ok := len(q["code"]) == 1 && q.Get("code") != "" && !q.Has("error") || len(q["error"]) == 1 && q.Get("error") != "" && !q.Has("code")
	return q, ok
}

type chatTokenResponse struct {
	Access   string `json:"access_token"`
	Refresh  string `json:"refresh_token"`
	ID       string `json:"id_token"`
	Type     string `json:"token_type"`
	Expiry   int64  `json:"expires_in"`
	Scope    string `json:"scope"`
	Earliest any    `json:"earliest_refresh_at"`
	Error    string `json:"error"`
}

func (t chatTokenResponse) earliest() any {
	switch v := t.Earliest.(type) {
	case float64:
		return int64(v * 1000)
	case string:
		if d, err := time.Parse(time.RFC3339Nano, v); err == nil {
			return d.UnixMilli()
		}
	}
	return nil
}
func matchesChatRegistration(profile, record object, redirect string) bool {
	if subject := str(profile, "subject"); subject != "" && record["subject"] != subject {
		return false
	}
	if saved := str(profile, "redirectUri"); saved != "" {
		before, e1 := url.Parse(saved)
		after, e2 := url.Parse(redirect)
		return e1 == nil && e2 == nil && before.Scheme == after.Scheme && before.Hostname() == after.Hostname() && before.Path == after.Path
	}
	return true
}

func chatExchange(ctx context.Context, endpoint string, form url.Values) (chatTokenResponse, error) {
	var t chatTokenResponse
	status, err := chatRequest(ctx, endpoint, form, &t)
	if t.Error == "invalid_grant" {
		return t, errors.New("This sign-in code expired. Reconnect the saved ChatGPT profile to start a fresh sign-in.")
	}
	if err != nil || status < 200 || status >= 300 || t.Access == "" || t.Expiry <= 0 {
		return t, errors.New("ChatGPT sign-in is temporarily unavailable. Try again.")
	}
	return t, nil
}

func verifyChatIdentity(ctx context.Context, d chatDiscovery, idToken, audience, nonce string) (jwt.MapClaims, error) {
	failure := errors.New("ChatGPT sign-in could not be verified. Start again.")
	var keys jose.JSONWebKeySet
	if code, err := chatRequest(ctx, d.Keys, nil, &keys); err != nil || code != 200 {
		return nil, failure
	}
	t, err := jwt.Parse(idToken, func(token *jwt.Token) (any, error) {
		var matches []jwt.VerificationKey
		for _, k := range keys.Keys {
			kid, has := token.Header["kid"].(string)
			if !k.Valid() || !k.IsPublic() || has && k.KeyID != kid || k.Algorithm != "" && k.Algorithm != token.Method.Alg() || k.Use != "" && k.Use != "sig" {
				continue
			}
			matches = append(matches, k.Key)
		}
		return jwt.VerificationKeySet{Keys: matches}, nil
	}, jwt.WithValidMethods([]string{"RS256", "ES256"}), jwt.WithIssuer(d.Issuer), jwt.WithAudience(audience), jwt.WithLeeway(5*time.Second), jwt.WithExpirationRequired())
	if err != nil || !t.Valid {
		return nil, failure
	}
	c := t.Claims.(jwt.MapClaims)
	sub, ok := c["sub"].(string)
	if !ok || sub == "" || c["nonce"] != nonce {
		return nil, failure
	}
	return c, nil
}

func chatFinish(ctx context.Context, d chatDiscovery, q url.Values, f *chatSignIn, profile object) (object, error) {
	if e := q.Get("error"); e != "" {
		if e == "access_denied" {
			return nil, errors.New("ChatGPT sign-in was declined. Sign in again when you are ready.")
		}
		return nil, errors.New("ChatGPT sign-in could not be completed.")
	}
	id := str(profile, "clientId")
	if strings.Contains(str(profile, "redirectUri"), "//localhost:") {
		id = ""
	}
	if id == "" {
		id = q.Get("client_id")
	}
	if !chatClientID.MatchString(id) || q.Has("client_id") && q.Get("client_id") != id {
		return nil, errors.New("ChatGPT registration is incomplete. Start sign-in again.")
	}
	t, err := chatExchange(ctx, d.Token, url.Values{"grant_type": {"authorization_code"}, "client_id": {id}, "code": {q.Get("code")}, "code_verifier": {f.verifier}, "redirect_uri": {f.redirect}, "resource": {chatResource}})
	if err != nil {
		return nil, err
	}
	if t.ID == "" {
		return nil, errors.New("ChatGPT did not return a verified identity. Sign in again.")
	}
	c, err := verifyChatIdentity(ctx, d, t.ID, id, f.nonce)
	if err != nil {
		return nil, err
	}
	if sub := str(profile, "subject"); sub != "" && sub != c["sub"] {
		return nil, errors.New("This sign-in returned a different ChatGPT account. Use the different-account sign-in option instead. Your saved connection is unchanged.")
	}
	if !strings.EqualFold(t.Type, "bearer") {
		return nil, errors.New("ChatGPT returned an unsupported connection. Sign in again.")
	}
	record := object{"clientId": id, "accessToken": t.Access, "refreshToken": nil, "idToken": t.ID, "issuer": d.Issuer, "expiresAt": time.Now().UnixMilli() + 1000*t.Expiry, "earliestRefreshAt": t.earliest(), "scopes": strings.Fields(t.Scope), "subject": c["sub"], "email": nil}
	if email, ok := c["email"].(string); ok {
		record["email"] = email
	}
	if t.Refresh != "" {
		record["refreshToken"] = t.Refresh
	}
	return record, nil
}
