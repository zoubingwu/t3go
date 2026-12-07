package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"
)

const githubAppName = "T3 Code for GitHub"
const githubAppHost = "github.com"

type githubAppSession struct {
	AccessToken           string   `json:"accessToken"`
	AccessTokenExpiresAt  *float64 `json:"accessTokenExpiresAt"`
	RefreshToken          *string  `json:"refreshToken"`
	RefreshTokenExpiresAt *float64 `json:"refreshTokenExpiresAt"`
}

func parseAppSession(raw string) *githubAppSession {
	var fields object
	if json.Unmarshal([]byte(raw), &fields) != nil {
		return nil
	}
	if _, ok := fields["accessToken"].(string); !ok {
		return nil
	}
	for _, key := range []string{"accessTokenExpiresAt", "refreshToken", "refreshTokenExpiresAt"} {
		if _, ok := fields[key]; !ok {
			return nil
		}
	}
	var session githubAppSession
	if json.Unmarshal([]byte(raw), &session) != nil {
		return nil
	}
	return &session
}

func (s *Server) appSessionLiteral(fields object) string {
	literal, _ := githubHostValue(asObject(fields["signIns"]), githubAppHost).(string)
	if literal == secretMarker {
		data, _ := s.readSlot(githubSecretPrefix("signIns") + "-" + base64.RawURLEncoding.EncodeToString([]byte(githubAppHost)))
		return string(data)
	}
	return literal
}

func (s *Server) readAppSession() string {
	s.hostFiles.RLock()
	defer s.hostFiles.RUnlock()
	raw, _ := readSettingsData(s.settingsPath())
	return s.appSessionLiteral(githubHostSettings(raw))
}

var errAppSessionChanged = errors.New("GitHub App session changed")

// Compare the token under the settings writer lock so a late refresh cannot undo sign-out.
func (s *Server) writeAppSession(from, next *githubAppSession) error {
	_, err := s.changeSettings(func(raw object) error {
		fields := githubHostSettings(raw)
		if from != nil {
			current := parseAppSession(s.appSessionLiteral(fields))
			if current == nil || current.AccessToken != from.AccessToken {
				return errAppSessionChanged
			}
		}
		signIns := hostTokens(asObject(fields["signIns"]))
		if next == nil {
			delete(signIns, githubAppHost)
		} else {
			encoded, err := json.Marshal(next)
			if err != nil {
				return err
			}
			signIns[githubAppHost] = string(encoded)
		}
		return patchSourceControlSettings(raw, object{"github": object{"signIns": signIns}})
	})
	return err
}

func (s *Server) githubAppForm(ctx context.Context, path string, form url.Values) (object, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	form.Set("client_id", s.githubAppClientID)
	req, err := http.NewRequestWithContext(ctx, "POST", "https://"+githubAppHost+path, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "t3code")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	client := s.githubHTTP()
	res, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &appResponseError{githubTransportCause(client, req, err)}
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil, fmt.Errorf("StatusCode: non 2xx status code (%d POST %s)", res.StatusCode, res.Request.URL)
	}
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}
	return decodeAppForm(body, path, fmt.Sprintf("%d POST %s", res.StatusCode, res.Request.URL))
}

func decodeAppForm(body []byte, path, request string) (object, error) {
	var value any
	if err := json.Unmarshal(body, &value); err != nil {
		nested := "Unexpected end of JSON input"
		var syntax *json.SyntaxError
		if errors.As(err, &syntax) && syntax.Offset > 0 && syntax.Offset <= int64(len(body)) && !strings.Contains(err.Error(), "unexpected end") {
			bad, _ := utf8.DecodeRune(body[syntax.Offset-1:])
			preview := string(body)
			if len(preview) > 20 {
				preview = preview[:10] + "..."
			}
			nested = fmt.Sprintf("Unexpected token '%c', %q is not valid JSON", bad, preview)
		}
		msg := "Decode error (" + request + ")"
		return nil, &appResponseError{namedCause("HttpClientError", msg, namedCause("SyntaxError", nested, nil))}
	}
	data := asObject(value)
	if data == nil {
		return nil, &appResponseError{namedCause("SchemaError", "Expected an object", nil)}
	}
	texts := []string{"device_code", "user_code", "verification_uri"}
	numbers := []string{"expires_in", "interval"}
	if path != "/login/device/code" {
		texts = []string{"access_token", "refresh_token"}
		numbers = append(numbers, "refresh_token_expires_in")
	}
	texts = append(texts, "error", "error_description")
	for _, fields := range []struct {
		keys []string
		kind string
	}{{texts, "string"}, {numbers, "number"}} {
		for _, k := range fields.keys {
			if data[k] == nil {
				delete(data, k)
				continue
			}
			_, text := data[k].(string)
			_, number := data[k].(float64)
			if fields.kind == "string" && !text || fields.kind == "number" && !number {
				return nil, &appResponseError{namedCause("SchemaError", fmt.Sprintf("Expected %s | null\n  at [%q]", fields.kind, k), nil)}
			}
		}
	}
	return data, nil
}

func appSessionFrom(reply object, now float64) *githubAppSession {
	expires := func(key string) *float64 {
		if seconds, ok := reply[key].(float64); ok {
			v := now + seconds*1000
			return &v
		}
		return nil
	}
	session := &githubAppSession{AccessToken: str(reply, "access_token"), AccessTokenExpiresAt: expires("expires_in"), RefreshTokenExpiresAt: expires("refresh_token_expires_in")}
	if t, ok := reply["refresh_token"].(string); ok {
		session.RefreshToken = &t
	}
	return session
}

func (s *Server) invalidateAppToken(host, token string) {
	if s.githubAppClientID == "" || host != githubAppHost {
		return
	}
	session := parseAppSession(s.readAppSession())
	if session != nil && session.AccessToken == token {
		s.appLogin.mu.Lock()
		if s.appLogin.refused == nil {
			s.appLogin.refused = map[string]bool{}
		}
		s.appLogin.refused[token] = true
		s.appLogin.mu.Unlock()
	}
}

func (s *Server) currentAppSession() (session *githubAppSession, fresh, refused bool) {
	session = parseAppSession(s.readAppSession())
	if session == nil {
		return
	}
	s.appLogin.mu.Lock()
	refused = s.appLogin.refused[session.AccessToken]
	s.appLogin.mu.Unlock()
	fresh = !refused && (session.AccessTokenExpiresAt == nil || *session.AccessTokenExpiresAt > float64(time.Now().UnixMilli())+300000)
	return
}

func (s *Server) githubAppToken(ctx context.Context, host string) (string, *githubFailure) {
	if s.githubAppClientID == "" || host != githubAppHost {
		return "", nil
	}
	session, fresh, _ := s.currentAppSession()
	if session == nil {
		return "", nil
	}
	if fresh {
		return session.AccessToken, nil
	}
	app := &s.appLogin
	app.mu.Lock()
	if app.refresh == nil {
		app.refresh = make(chan struct{}, 1)
	}
	lock := app.refresh
	app.mu.Unlock()
	select {
	case lock <- struct{}{}:
		defer func() { <-lock }()
	case <-ctx.Done():
		return "", githubAppRefreshError()
	}
	session, fresh, refused := s.currentAppSession()
	if session == nil {
		return "", nil
	}
	if fresh {
		return session.AccessToken, nil
	}
	now := float64(time.Now().UnixMilli())
	if session.RefreshToken == nil || (session.RefreshTokenExpiresAt != nil && *session.RefreshTokenExpiresAt <= now) {
		_ = s.writeAppSession(session, nil)
		return "", nil
	}
	reply, err := s.githubAppForm(ctx, "/login/oauth/access_token", url.Values{"refresh_token": {*session.RefreshToken}, "grant_type": {"refresh_token"}})
	if err == nil && (reply["error"] == "bad_refresh_token" || reply["error"] == "incorrect_client_credentials") {
		_ = s.writeAppSession(session, nil)
		return "", nil
	}
	if _, ok := reply["access_token"].(string); err != nil || !ok {
		if !refused && (session.AccessTokenExpiresAt == nil || *session.AccessTokenExpiresAt > now) {
			return session.AccessToken, nil
		}
		return "", githubAppRefreshError()
	}
	next := appSessionFrom(reply, now)
	for attempt := 0; attempt < 3; attempt++ {
		err = s.writeAppSession(session, next)
		if err == nil {
			break
		}
		if errors.Is(err, errAppSessionChanged) {
			if newer := parseAppSession(s.readAppSession()); newer != nil {
				return newer.AccessToken, nil
			}
			return "", nil
		}
		if attempt < 2 {
			select {
			case <-ctx.Done():
				return "", githubAppRefreshError()
			case <-time.After(250 * time.Millisecond):
			}
		}
	}
	return next.AccessToken, nil
}

func githubAppRefreshError() *githubFailure {
	return githubError("GitHubAppSessionError", "Could not refresh the "+githubAppName+" sign-in for github.com. Check the server's connection to GitHub, or sign in again in Settings → Source control & issues.")
}

type appResponseError struct{ cause object }

func (e *appResponseError) Error() string { return str(e.cause, "message") }
func appFormCause(err error) object {
	var response *appResponseError
	if errors.As(err, &response) {
		return response.cause
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return namedCause("TimeoutError", "Operation timed out after '15s'", nil)
	}
	return namedCause("HttpClientError", err.Error(), nil)
}
