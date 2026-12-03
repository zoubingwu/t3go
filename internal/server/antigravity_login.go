package server

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"t3go/internal/codex"
)

const agyCodeRedirect = "https://antigravity.google/oauth-callback"
const agyLoginPrefix = "Open the following link to authenticate the ACP server: "

var agyCode = regexp.MustCompile(`^[\w./~-]+$`)
var errAgyURL = errors.New("Antigravity returned an invalid Google sign-in URL.")

func antigravityIdle(id string) object {
	return object{"instanceId": id, "phase": "idle", "flowId": nil, "expiresAt": nil, "authorizationUrl": nil, "interaction": nil, "message": nil, "credentialOwner": "provider"}
}

func parseAgyURL(raw string) (*url.URL, bool) {
	if len(raw) > 16384 || strings.IndexFunc(raw, unicode.IsSpace) >= 0 {
		return nil, false
	}
	u, err := url.Parse(raw)
	return u, err == nil && u.User == nil && u.Fragment == ""
}

func (c *chatController) agyLink(f *chatSignIn, raw string, personal bool) error {
	u, ok := parseAgyURL(raw)
	if !ok || u.Scheme != "https" || u.Host != "accounts.google.com" {
		return errAgyURL
	}
	q := u.Query()
	state := q.Get("state")
	redirect := q.Get("redirect_uri")
	if len(q["state"]) != 1 || state == "" || len(state) > 512 || strings.IndexFunc(state, unicode.IsSpace) >= 0 || len(q["redirect_uri"]) != 1 || len(q["response_type"]) != 1 || q.Get("response_type") != "code" {
		return errAgyURL
	}
	msg := "Open the Google sign-in link, then paste the code from the Antigravity page here."
	interaction := object{"type": "credentials", "id": f.id, "fields": []object{{"name": "code", "label": "Code from the Antigravity page", "secret": false}}}
	if personal {
		if redirect != agyCodeRedirect || u.Path != "/o/oauth2/auth" {
			return errAgyURL
		}
	} else {
		cb, ok := parseAgyURL(redirect)
		if !ok || cb.Scheme != "http" || cb.Hostname() != "127.0.0.1" || cb.Path != "/" || cb.RawQuery != "" || u.Path != "/o/oauth2/v2/auth" {
			return errAgyURL
		}
		port, err := strconv.Atoi(cb.Port())
		if err != nil || port < 1024 || port > 65535 {
			return errAgyURL
		}
		interaction = object{"type": "browser", "id": f.id, "url": raw, "requiresConsent": false, "acceptsCallback": true}
		msg = "Open the Google sign-in link. If you are remote, paste the redirect URL here."
	}
	c.Lock()
	defer c.Unlock()
	if c.active != f {
		return context.Canceled
	}
	if f.redirect != "" {
		if f.redirect == redirect && f.state == state {
			return nil
		}
		return errAgyURL
	}
	f.redirect, f.state = redirect, state
	c.transition(f, "waiting", msg, object{"authorizationUrl": raw, "interaction": interaction})
	return nil
}

func (c *chatController) antigravityResponse(id, op string, f *chatSignIn, p object) (object, error) {
	if c.current.state["phase"] != "waiting" || f.used {
		return nil, providerAuthError(id, op, "Wait for the Google sign-in link before sending a response.")
	}
	val := strings.TrimSpace(rawString(p, "callbackUrl"))
	if f.redirect == agyCodeRedirect {
		res := asObject(p["response"])
		if op != "respond" || p["interactionId"] != f.id || res["type"] != "credentials" {
			return nil, providerAuthError(id, op, "Paste the code from the Antigravity page.")
		}
		val = strings.TrimSpace(rawString(asObject(res["values"]), "code"))
	} else if op != "complete" {
		return nil, providerAuthError(id, op, "Paste the complete redirect URL.")
	}
	if f.redirect != agyCodeRedirect || len(val) > 2048 || !agyCode.MatchString(val) {
		u, ok := parseAgyURL(val)
		if !ok || u.Scheme+"://"+u.Host+u.EscapedPath() != f.redirect {
			return nil, providerAuthError(id, op, "This URL does not belong to the current sign-in.")
		}
		q := u.Query()
		if len(q["state"]) != 1 || q.Get("state") != f.state || (len(q["code"]) != 1 || q.Get("code") == "") && !(f.redirect != agyCodeRedirect && len(q["error"]) == 1 && q.Get("error") != "") {
			return nil, providerAuthError(id, op, "Invalid Google sign-in response.")
		}
	}
	f.used = true
	f.reply <- url.Values{"response": {val}}
	return c.transition(f, "verifying", "Waiting for Google to finish sign-in.", nil), nil
}

func (c *chatController) authenticateAntigravity(ctx context.Context, s *Server, id string, entry object, f *chatSignIn) {
	defer f.cancel()
	c.nativeAuth.Lock()
	defer c.nativeAuth.Unlock()
	err := ctx.Err()
	if err == nil {
		err = s.stopSignedOutSessions(id)
	}
	if err == nil {
		err = c.agySession(ctx, s, id, entry, f, false)
	}
	c.Lock()
	defer c.Unlock()
	if c.active != f {
		return
	}
	c.active = nil
	if err != nil {
		msg := "Antigravity sign-in failed. Check the provider settings and try again."
		if ctx.Err() == context.DeadlineExceeded {
			msg = "Sign-in expired. Start again."
		}
		c.transition(f, "failed", msg, object{"expiresAt": nil})
		return
	}
	c.transition(f, "succeeded", "Sign-in complete.", object{"expiresAt": nil})
	s.jobs.Go(func() { _, _ = s.refreshProviderRegistry(s.ctx, object{"instanceId": id}, true) })
}

func (c *chatController) agySession(ctx context.Context, s *Server, id string, entry object, f *chatSignIn, logout bool) error {
	cwd, err := os.MkdirTemp("", "t3go-agy-setup-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(cwd)
	method := antigravityAuth(asObject(entry["config"]))
	if !logout && method == "oauth-personal" {
		if err := c.agyCodeLogin(ctx, s, id, entry, cwd, f); err != nil {
			return err
		}
	}
	cmd, err := s.antigravityCommand(ctx, id, entry, cwd)
	if err != nil {
		return err
	}
	cleanup, err := antigravityTemp(cmd)
	if err != nil {
		return err
	}
	defer cleanup()
	cli, err := codex.StartStdio(cmd, true)
	if err != nil {
		return err
	}
	defer cli.Close()
	if !logout && method == "oauth-business" {
		// The provider also accepts the browser's direct loopback callback.
		// Keep reading ACP while a remote phone may submit its redirect URL.
		forwardCtx, cancelForward := context.WithCancel(ctx)
		var forwarding sync.WaitGroup
		defer func() { cancelForward(); forwarding.Wait() }()
		var start sync.Once
		cli.StdoutLine = func(line string) (bool, error) {
			raw, found := strings.CutPrefix(line, agyLoginPrefix)
			if !found {
				return false, nil
			}
			if err := c.agyLink(f, strings.TrimSpace(raw), false); err != nil {
				return true, err
			}
			start.Do(func() {
				forwarding.Go(func() {
					select {
					case <-forwardCtx.Done():
					case data := <-f.reply:
						if err := forwardAgyCallback(forwardCtx, data.Get("response")); err != nil {
							f.cancel()
						}
					}
				})
			})
			return true, nil
		}
	}
	init, err := acpInitialize(cli, "antigravity")
	if err != nil {
		return err
	}
	if logout {
		if asObject(asObject(init["agentCapabilities"])["auth"])["logout"] == nil {
			return errors.New("This Antigravity version does not support sign-out.")
		}
		_, err = cli.Call("logout", object{})
		return err
	}
	if _, err = cli.Call("authenticate", object{"methodId": method}); err != nil {
		return err
	}
	session, err := cli.Call("session/new", object{"cwd": cwd, "mcpServers": []object{}})
	if err != nil {
		return err
	}
	s.rememberAntigravityModels(id, method, session)
	return nil
}

func forwardAgyCallback(ctx context.Context, raw string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return err
	}
	transport := &http.Transport{DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	client := http.Client{Transport: transport, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return errors.New("Antigravity rejected the Google callback.")
	}
	return nil
}

func (c *chatController) agyCodeLogin(ctx context.Context, s *Server, id string, entry object, cwd string, f *chatSignIn) error {
	child, stop := context.WithCancel(ctx)
	defer stop()
	cmd, err := s.antigravityCommand(child, id, entry, cwd)
	if err != nil {
		return err
	}
	cmd.Args = append(cmd.Args, "--login")
	cmd.Env = slices.DeleteFunc(cmd.Env, func(v string) bool {
		return strings.HasPrefix(v, "DISPLAY=") || strings.HasPrefix(v, "WAYLAND_DISPLAY=")
	})
	cleanup, err := antigravityTemp(cmd)
	if err != nil {
		return err
	}
	defer cleanup()
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	defer out.Close()
	if err = cmd.Start(); err != nil {
		return err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		select {
		case <-child.Done():
		case data := <-f.reply:
			if _, err := io.WriteString(in, data.Get("response")+"\n"); err != nil {
				stop()
			}
			in.Close()
		}
	}()
	scan := bufio.NewScanner(out)
	for scan.Scan() {
		line := strings.TrimSpace(scan.Text())
		if strings.HasPrefix(line, "https://accounts.google.com/") {
			if err = c.agyLink(f, line, true); err != nil {
				stop()
				break
			}
		}
	}
	if scan.Err() != nil {
		stop()
		err = scan.Err()
	}
	waited := cmd.Wait()
	stop()
	<-done
	if err != nil {
		return err
	}
	return waited
}

func (c *chatController) antigravityLogout(s *Server, id string, entry object) (object, error) {
	c.Lock()
	if c.stopping {
		c.Unlock()
		return nil, providerAuthError(id, "logout", "Antigravity setup is already stopping.")
	}
	c.stopping = true
	if c.active != nil {
		c.active.cancel()
		c.active = nil
	}
	c.Unlock()
	c.nativeAuth.Lock()
	ctx, stop := context.WithTimeout(s.ctx, 2*time.Minute)
	defer stop()
	err := s.stopSignedOutSessions(id)
	if err == nil {
		err = c.agySession(ctx, s, id, entry, nil, true)
	}
	c.nativeAuth.Unlock()
	c.Lock()
	defer c.Unlock()
	c.stopping = false
	state := antigravityIdle(id)
	if err != nil {
		state["phase"], state["message"] = "failed", "Antigravity sign-out failed. Try again."
		c.publish("", state)
		return nil, providerAuthError(id, "logout", rawString(state, "message"))
	}
	_ = os.Remove(filepath.Join(s.antigravityHome(id), "t3go-models.json"))
	state["message"] = "Signed out."
	c.publish("", state)
	s.jobs.Go(func() { _, _ = s.refreshProviderRegistry(s.ctx, object{"instanceId": id}, true) })
	return state, nil
}
