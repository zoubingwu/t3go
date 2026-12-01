package server

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

type githubAppLogin struct {
	mu      sync.Mutex
	pending *deviceLogin
	refused map[string]bool
	refresh chan struct{}
}

type deviceLogin struct {
	done   chan struct{}
	cancel context.CancelFunc
	err    error
}

func (d *deviceLogin) finish(err error) {
	select {
	case <-d.done:
	default:
		d.err = err
		close(d.done)
	}
}

var sourceProviderKind = regexp.MustCompile("^[a-z][a-z0-9-]*$")

func decodeSignInInput(p object) error {
	provider, err := inputString(p, "provider", true, true, 64)
	if err != nil {
		return err
	}
	if !sourceProviderKind.MatchString(provider) {
		return errors.New("Expected a string matching the RegExp ^[a-z][a-z0-9-]*$\n  at [\"provider\"]")
	}
	host, err := inputString(p, "host", true, true, 0)
	if err != nil {
		return err
	}
	p["provider"], p["host"] = provider, host
	return nil
}

func signInError(provider, host, reason, detail string, cause object) error {
	e := object{"_tag": "SourceControlSignInError", "provider": provider, "host": host, "reason": reason, "detail": detail}
	if cause != nil {
		e["cause"] = cause
	}
	return &rpcFailure{value: e}
}

func (s *Server) signInCall(ctx context.Context, method string, p object) (any, error) {
	provider, raw := str(p, "provider"), str(p, "host")
	if provider != "github" {
		return nil, signInError(provider, raw, "unsupported", "This server cannot sign in to "+provider+". Use a token or the host's CLI.", nil)
	}
	host := strings.ToLower(raw)
	switch method {
	case "sourceControl.signInStart":
		if s.githubAppClientID == "" {
			return nil, signInError(provider, host, "unsupported", "This server is not set up to sign in with "+githubAppName+".", nil)
		}
		if host != githubAppHost {
			return nil, signInError(provider, host, "unsupported", githubAppName+" only signs in to github.com. Use a token or the GitHub CLI for "+host+".", nil)
		}
		return s.startDeviceLogin(ctx)
	case "sourceControl.signInCancel":
		s.appLogin.mu.Lock()
		defer s.appLogin.mu.Unlock()
		if d := s.appLogin.pending; host == githubAppHost && d != nil {
			d.finish(signInError(provider, host, "cancelled", "The sign-in was cancelled.", nil))
			d.cancel()
		}
		return nil, nil
	default:
		s.appLogin.mu.Lock()
		d := s.appLogin.pending
		s.appLogin.mu.Unlock()
		if host != githubAppHost || d == nil {
			return nil, signInError(provider, host, "not-started", "No sign-in is in progress. Start again.", nil)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-d.done:
		}
		if d.err != nil {
			return nil, d.err
		}
		s.github.coverage.invalidate(host)
		token, failure := s.githubAppToken(ctx, host)
		var viewer any
		if token != "" && failure == nil {
			viewer, failure = s.githubSend(ctx, host, token, "/user", nil, githubHTTPOptions{quota: githubQuotaReserve})
		}
		if login, ok := asObject(viewer)["login"].(string); ok && strings.TrimSpace(login) != "" {
			return object{"account": strings.TrimSpace(login)}, nil
		}
		cause := namedCause("GitHubApiAuthenticationError", "GitHub refused the credential for "+host+". Run `gh auth login --hostname "+host+"` and retry.", nil)
		if failure != nil && failure.cause["_id"] != "Cause" {
			cause = failure.cause
		}
		return nil, signInError(provider, raw, "failed", "Signed in, but GitHub would not say which account it belongs to.", cause)
	}
}

func (s *Server) startDeviceLogin(ctx context.Context) (any, error) {
	code, err := s.githubAppForm(ctx, "/login/device/code", url.Values{})
	if err != nil {
		return nil, signInError("github", githubAppHost, "failed", "The server could not reach GitHub to start the sign-in.", appFormCause(err))
	}
	seconds, ok := code["expires_in"].(float64)
	if code["device_code"] == nil || code["user_code"] == nil || code["verification_uri"] == nil || !ok {
		return nil, signInError("github", githubAppHost, "failed", appErrorDetail(code, "GitHub would not start the sign-in"), nil)
	}
	expires := float64(time.Now().UnixMilli()) + seconds*1000
	interval, ok := code["interval"].(float64)
	if !ok {
		interval = 5
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		return nil, context.Canceled
	}
	s.jobs.Add(1)
	s.mu.Unlock()
	app := &s.appLogin
	app.mu.Lock()
	if previous := app.pending; previous != nil {
		previous.finish(signInError("github", githubAppHost, "failed", "A newer sign-in replaced this one.", nil))
		previous.cancel()
	}
	worker, cancel := context.WithCancel(s.ctx)
	d := &deviceLogin{cancel: cancel, done: make(chan struct{})}
	app.pending = d
	app.mu.Unlock()
	go func() {
		defer s.jobs.Done()
		defer cancel()
		session, err := s.pollDeviceLogin(worker, str(code, "device_code"), expires, interval)
		app.mu.Lock()
		defer app.mu.Unlock()
		if app.pending != d || worker.Err() != nil {
			return
		}
		if err == nil {
			if e := s.writeAppSession(nil, session); e != nil {
				err = signInError("github", githubAppHost, "failed", "The server could not save the sign-in.", appSaveCause(e))
			} else {
				app.refused = nil
			}
		}
		d.finish(err)
	}()
	return object{"userCode": strings.TrimSpace(str(code, "user_code")), "verificationUri": strings.TrimSpace(str(code, "verification_uri")), "expiresAt": expires}, nil
}

func appSaveCause(err error) object {
	var f *rpcFailure
	if errors.As(err, &f) && f.value["_tag"] == "ServerSettingsError" {
		return namedCause("ServerSettingsError", "Server settings "+str(f.value, "operation")+" failed at "+str(f.value, "settingsPath")+".", asObject(f.value["cause"]))
	}
	return namedCause("Error", err.Error(), nil)
}

func appErrorDetail(reply object, prefix string) string {
	if detail, ok := reply["error_description"].(string); ok {
		return detail
	}
	reason, ok := reply["error"].(string)
	if !ok {
		reason = "no reason given"
	}
	return prefix + " (" + reason + ")."
}

func (s *Server) pollDeviceLogin(ctx context.Context, code string, expires, interval float64) (*githubAppSession, error) {
	for {
		select {
		case <-time.After(time.Duration(interval * float64(time.Second))):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if float64(time.Now().UnixMilli()) >= expires {
			return nil, signInError("github", githubAppHost, "expired", "The sign-in code expired. Start again.", nil)
		}
		reply, err := s.githubAppForm(ctx, "/login/oauth/access_token", url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:device_code"}, "device_code": {code}})
		if err != nil {
			continue
		}
		if _, ok := reply["access_token"].(string); ok {
			return appSessionFrom(reply, float64(time.Now().UnixMilli())), nil
		}
		switch reply["error"] {
		case "authorization_pending":
		case "slow_down":
			if next, ok := reply["interval"].(float64); ok {
				interval = next
			} else {
				interval += 5
			}
		case "access_denied":
			return nil, signInError("github", githubAppHost, "denied", "The sign-in was cancelled on GitHub.", nil)
		case "expired_token":
			return nil, signInError("github", githubAppHost, "expired", "The sign-in code expired. Start again.", nil)
		default:
			return nil, signInError("github", githubAppHost, "failed", appErrorDetail(reply, "GitHub refused the sign-in"), nil)
		}
	}
}
