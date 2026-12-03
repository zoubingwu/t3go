package server

import (
	"context"
	"errors"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

type chatAuthState struct {
	state   object
	owner   string
	next    *chatAuthState
	changed chan struct{}
}

type chatSignIn struct {
	id, owner, method, state, nonce, verifier, redirect string
	reply                                               chan url.Values
	used                                                bool
	cancel                                              context.CancelFunc
}

type chatController struct {
	sync.Mutex
	store      chatAccountStore
	current    *chatAuthState
	active     *chatSignIn
	stopping   bool
	nativeAuth sync.Mutex
}

func providerAuthError(id, op, detail string) error {
	return &rpcFailure{object{"_tag": "ProviderSetupError", "instanceId": id, "operation": op, "detail": detail}}
}

func (s *Server) chatController(id, op string) (*chatController, error) {
	settings, err := s.runtimeSettings()
	if err != nil {
		return nil, err
	}
	return s.managedChatController(settings, id, op)
}

func (s *Server) managedChatController(settings object, id, op string) (*chatController, error) {
	p := configuredProvider(settings, id)
	if p.driver == "" {
		return nil, providerAuthError(id, op, "This provider instance is no longer available.")
	}
	instance := asObject(asObject(settings["providerInstances"])[id])
	if p.driver != "codex" || asObject(instance["config"])["setupMode"] != "managed" {
		return nil, providerAuthError(id, op, "This provider does not support sign-in in T3 Code.")
	}
	if v, ok := s.chatControllers.Load(id); ok {
		return v.(*chatController), nil
	}
	controller := &chatController{store: chatAccountStore{s.dir, id}}
	accounts, err := controller.store.load()
	if err != nil {
		return nil, providerAuthError(id, op, err.Error())
	}
	controller.publish("", chatIdleState(id, accounts))
	v, _ := s.chatControllers.LoadOrStore(id, controller)
	return v.(*chatController), nil
}

func (s *Server) providerAuthController(id, op string) (*chatController, object, error) {
	settings, err := s.runtimeSettings()
	if err != nil {
		return nil, nil, err
	}
	if configuredProvider(settings, id).driver != "antigravity" {
		c, err := s.managedChatController(settings, id, op)
		return c, nil, err
	}
	entry := asObject(asObject(settings["providerInstances"])[id])
	key := struct{ Antigravity string }{id}
	if existing, ok := s.chatControllers.Load(key); ok {
		return existing.(*chatController), entry, nil
	}
	c := &chatController{}
	c.publish("", antigravityIdle(id))
	stored, _ := s.chatControllers.LoadOrStore(key, c)
	return stored.(*chatController), entry, nil
}

func chatIdleState(id string, a chatAccounts) object {
	return object{"instanceId": id, "phase": "idle", "flowId": nil, "expiresAt": nil, "message": nil, "authorizationUrl": nil, "interaction": nil, "credentialOwner": "t3", "methods": a.methods()}
}

func (c *chatController) publish(owner string, state object) {
	next := &chatAuthState{state: state, owner: owner, changed: make(chan struct{})}
	if prev := c.current; prev != nil {
		prev.next = next
		close(prev.changed)
	}
	c.current = next
}

func (c *chatController) transition(f *chatSignIn, phase, message string, extra object) object {
	state := maps.Clone(c.current.state)
	state["phase"], state["message"], state["interaction"], state["authorizationUrl"] = phase, message, nil, nil
	maps.Copy(state, extra)
	c.publish(f.owner, state)
	return state
}

func (c *socket) streamProviderAuth(ctx context.Context, f rpcFrame, acks <-chan struct{}) {
	if !c.allowed(f.ID, "providers:manage") {
		return
	}
	controller, _, err := c.providerAuthController(str(f.Payload, "instanceId"), "subscribe")
	if err != nil {
		c.failError(f.ID, err)
		return
	}
	controller.Lock()
	event := controller.current
	controller.Unlock()
	var window chunkWindow
	for {
		state := event.state
		if event.owner != "" && event.owner != c.session.ID {
			state = maps.Clone(state)
			state["flowId"], state["expiresAt"], state["authorizationUrl"], state["interaction"] = nil, nil, nil, nil
			if state["phase"] == "starting" || state["phase"] == "waiting" || state["phase"] == "verifying" {
				state["message"] = "Sign-in is in progress in another client."
			}
		}
		if acks != nil && !window.acquire(ctx, acks) {
			return
		}
		if c.write(object{"_tag": "Chunk", "requestId": f.ID, "values": []object{state}}) != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-event.changed:
			event = event.next
		}
	}
}

func (s *socket) providerAuth(method string, p object) (object, error) {
	op := strings.TrimPrefix(method, "provider.auth.")
	id := str(p, "instanceId")
	c, agy, err := s.providerAuthController(id, op)
	if err != nil {
		return nil, err
	}
	if op == "logout" {
		if agy != nil {
			return c.antigravityLogout(s.Server, id, agy)
		}
		return c.logout(s.Server)
	}
	c.Lock()
	defer c.Unlock()
	if c.stopping {
		return nil, providerAuthError(id, op, "Provider setup is already stopping.")
	}
	flow := c.active
	if op == "start" {
		if flow != nil {
			if flow.owner == s.session.ID {
				return c.current.state, nil
			}
			return nil, providerAuthError(id, op, "Provider setup is already in progress.")
		}
		expiry := time.Now().Add(5 * time.Minute)
		ctx, cancel := context.WithDeadline(s.ctx, expiry)
		flow = &chatSignIn{id: uuid.NewString(), owner: s.session.ID, method: str(p, "methodId"), state: chatRandom(32), nonce: chatRandom(32), verifier: chatRandom(64), reply: make(chan url.Values, 1), cancel: cancel}
		c.active = flow
		state := c.transition(flow, "starting", "Starting sign-in.", object{"flowId": flow.id, "expiresAt": iso(expiry)})
		if agy != nil {
			s.jobs.Go(func() { c.authenticateAntigravity(ctx, s.Server, id, agy, flow) })
		} else {
			s.jobs.Go(func() { c.authenticate(ctx, s.Server, flow, p) })
		}
		return state, nil
	}
	if flow == nil || flow.owner != s.session.ID || flow.id != p["flowId"] {
		return nil, providerAuthError(id, "respond", "This sign-in is no longer active in this client.")
	}
	switch op {
	case "cancel":
		flow.cancel()
		c.active = nil
		return c.transition(flow, "cancelled", "Sign-in cancelled.", object{"expiresAt": nil}), nil
	case "respond", "complete":
		if agy != nil {
			return c.antigravityResponse(id, op, flow, p)
		}
		if op == "respond" {
			return nil, providerAuthError(id, op, "This sign-in interaction is no longer available.")
		}
		if c.current.state["phase"] != "waiting" {
			return nil, providerAuthError(id, op, "This sign-in does not accept a redirect URL.")
		}
		if !c.deliver(flow, str(p, "callbackUrl")) {
			return nil, providerAuthError(id, "complete", "This redirect URL does not belong to the active ChatGPT sign-in.")
		}
		return c.current.state, nil
	default:
		return nil, providerAuthError(id, "respond", "This sign-in interaction is no longer available.")
	}
}

func (c *chatController) deliver(f *chatSignIn, raw string) bool {
	if c.active != f || f.used {
		return false
	}
	q, ok := chatCallback(raw, f.redirect, f.state)
	if !ok {
		return false
	}
	f.used = true
	f.reply <- q
	return true
}

func (c *chatController) authenticate(ctx context.Context, s *Server, f *chatSignIn, p object) {
	defer f.cancel()
	accounts, err := c.store.load()
	if err == nil && f.method != "" && !slices.ContainsFunc(accounts.methods(), func(m object) bool { return m["id"] == f.method }) {
		err = errors.New("The provider did not advertise this sign-in method.")
	}
	if err == nil {
		err = c.authorize(ctx, s, f, p, accounts)
	}
	c.Lock()
	defer c.Unlock()
	if c.active != f {
		return
	}
	if ctx.Err() == context.DeadlineExceeded {
		err = errors.New("Sign-in expired. Start again.")
	}
	c.active = nil
	extra := object{"expiresAt": nil}
	if updated, e := c.store.load(); e == nil {
		extra["methods"] = updated.methods()
	}
	if err != nil {
		c.transition(f, "failed", err.Error(), extra)
		return
	}
	c.transition(f, "succeeded", "Sign-in complete.", extra)
	s.jobs.Go(func() { _, _ = s.refreshProviderRegistry(s.ctx, object{"instanceId": c.store.instance}, true) })
}

func (c *chatController) authorize(ctx context.Context, s *Server, f *chatSignIn, p object, accounts chatAccounts) error {
	d, err := chatDiscover(ctx)
	if err != nil {
		return err
	}
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return errors.New("Could not start the local sign-in callback. Try again.")
	}
	defer l.Close()
	redirect := "http://" + l.Addr().String() + "/auth/callback"
	profile, session := accounts.selectedMethod(f.method)
	callback := make(chan bool, 1)
	if p["callbackMode"] == "client" {
		l.Close()
	} else {
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "GET" || r.URL.Path != "/auth/callback" {
				http.NotFound(w, r)
				return
			}
			c.Lock()
			used := f.used
			ok := c.deliver(f, redirect+"?"+r.URL.RawQuery)
			c.Unlock()
			if !ok {
				if used {
					w.WriteHeader(410)
					_, _ = w.Write([]byte("Sign-in is no longer active."))
				} else {
					w.WriteHeader(400)
					_, _ = w.Write([]byte("This response does not belong to the active sign-in."))
				}
				return
			}
			select {
			case success := <-callback:
				destination := chatReturnURL(str(p, "returnUrl"))
				if destination == "" {
					origin := s.localOrigin
					if s.DevURL != "" {
						origin = s.DevURL
					}
					if u, err := url.Parse(origin); err == nil {
						destination = u.ResolveReference(&url.URL{Path: "/welcome"}).String()
					}
				}
				chatCallbackPage(w, success, destination)
			case <-ctx.Done():
			}
		})
		server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
		go server.Serve(l)
		defer func() {
			stop, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_ = server.Shutdown(stop)
		}()
	}
	c.Lock()
	if c.active != f {
		c.Unlock()
		return context.Canceled
	}
	f.redirect = redirect
	auth := chatAuthorization(d, profile, session, redirect, f.state, f.nonce, f.verifier, s.id)
	c.transition(f, "waiting", "Complete sign-in to continue.", object{"authorizationUrl": auth, "interaction": object{"type": "browser", "id": f.id, "url": auth, "requiresConsent": false, "acceptsCallback": true}})
	c.Unlock()
	var q url.Values
	select {
	case <-ctx.Done():
		return ctx.Err()
	case q = <-f.reply:
	}
	c.Lock()
	if c.active != f {
		c.Unlock()
		return context.Canceled
	}
	if !q.Has("error") {
		c.transition(f, "verifying", "Checking provider sign-in.", nil)
	}
	c.Unlock()
	record, err := chatFinish(ctx, d, q, f, profile)
	if err == nil && !matchesChatRegistration(accounts.profile(str(record, "clientId")), record, redirect) {
		err = errors.New("ChatGPT returned a conflicting account registration. Start again.")
	}
	if err == nil {
		c.Lock()
		if c.active != f || ctx.Err() != nil {
			c.Unlock()
			return context.Canceled
		}
		err = c.store.save(accounts, record, redirect)
		c.Unlock()
		if err != nil {
			err = errors.New("Could not save the ChatGPT connection. Try again.")
		} else if !slices.Contains(record["scopes"].([]string), "chatgpt.tokens.use.direct") {
			err = errors.New("Signed in with ChatGPT, but token sharing is disabled. Sign in again and enable token sharing, or use another provider.")
		}
	}
	callback <- err == nil
	return err
}
