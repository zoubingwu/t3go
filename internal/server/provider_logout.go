package server

import (
	"context"
	"database/sql"
	"maps"
	"net/url"
	"time"
)

func (c *chatController) logout(s *Server) (object, error) {
	id := c.store.instance
	c.Lock()
	if c.stopping {
		c.Unlock()
		return nil, providerAuthError(id, "logout", "Provider setup is already stopping.")
	}
	c.stopping = true
	if c.active != nil {
		c.active.cancel()
		c.active = nil
	}
	c.Unlock()

	a, err := c.store.load()
	message := "Signed out."
	if err != nil {
		err = providerAuthError(id, "logout", err.Error())
	} else if err = s.stopSignedOutSessions(id); err == nil {
		if !revokeChatSession(s.ctx, a.session(str(a.credentials, "activeClientId"))) {
			message = "Signed out locally. Remote revocation could not be confirmed. Disconnect the app in ChatGPT Settings."
		}
		if c.store.clearActive(a) != nil {
			err = providerAuthError(id, "disconnect", "Could not clear the ChatGPT connection. Try again.")
		}
	}
	c.Lock()
	defer c.Unlock()
	c.stopping = false
	state := chatIdleState(id, a)
	state["message"] = message
	if err == nil {
		previous := maps.Clone(c.current.state)
		previous["methods"] = state["methods"]
		c.publish(c.current.owner, previous)
	}
	if err != nil {
		state["phase"], state["message"] = "failed", "Could not sign out. Try again."
	}
	c.publish("", state)
	if err != nil {
		return nil, err
	}
	s.jobs.Go(func() { _, _ = s.refreshProviderRegistry(s.ctx, object{"instanceId": id}, true) })
	return state, nil
}

func revokeChatSession(ctx context.Context, record object) bool {
	token := rawString(record, "refreshToken")
	if token == "" {
		return true
	}
	for _, delay := range []time.Duration{0, 250 * time.Millisecond, time.Second} {
		if delay > 0 {
			select {
			case <-ctx.Done():
				return false
			case <-time.After(delay):
			}
		}
		attempt, cancel := context.WithTimeout(ctx, 10*time.Second)
		endpoints, err := chatDiscover(attempt)
		var status int
		if err == nil {
			if endpoints.Revoke == "" {
				cancel()
				return false
			}
			status, err = chatRequest(attempt, endpoints.Revoke, url.Values{"token": {token}, "token_type_hint": {"refresh_token"}, "client_id": {rawString(record, "clientId")}}, nil)
		}
		cancel()
		if err == nil && status < 500 {
			return status == 200
		}
	}
	return false
}

func (s *Server) stopSignedOutSessions(instance string) error {
	fail := func() error {
		return providerAuthError(instance, "stopSessions", "Could not stop all sessions for this provider. Try again.")
	}
	rows, err := s.exportReaders.QueryContext(s.ctx, `SELECT thread_id,run_id FROM orchestration_v2_projection_runs WHERE provider_instance_id=? AND status IN ('preparing','starting','running','waiting')`, instance)
	if err != nil {
		return fail()
	}
	var waiting []<-chan struct{}
	for rows.Next() {
		var thread, run string
		if rows.Scan(&thread, &run) != nil {
			rows.Close()
			return fail()
		}
		s.mu.Lock()
		if t := s.runs[thread]; t != nil && t.id == run {
			t.cancel()
			waiting = append(waiting, t.done)
		}
		s.mu.Unlock()
	}
	rows.Close()
	if rows.Err() != nil {
		return fail()
	}
	for _, done := range waiting {
		select {
		case <-done:
		case <-s.ctx.Done():
			return fail()
		}
	}

	state := &s.codexSession
	state.mu.Lock()
	defer state.mu.Unlock()
	tx, err := s.db.BeginTx(s.ctx, nil)
	if err != nil {
		return fail()
	}
	defer tx.Rollback()
	sessions, err := storedObjects(tx, "OrchestrationV2ProviderSessionJson", `SELECT payload_json FROM orchestration_v2_projection_provider_sessions WHERE provider_instance_id=? AND status NOT IN ('stopped','error')`, instance)
	if err != nil {
		return fail()
	}
	var notify, released []string
	ts := now()
	for _, session := range sessions {
		id := rawString(session, "id")
		if !state.open[id] {
			continue
		}
		owners, err := stopProviderSession(tx, session, ts)
		if err != nil {
			return fail()
		}
		notify = append(notify, owners...)
		released = append(released, id)
	}
	if tx.Commit() != nil {
		return fail()
	}
	for _, id := range released {
		delete(state.open, id)
	}
	for _, thread := range notify {
		s.signalStream("thread/"+thread, false)
	}
	if len(notify) > 0 {
		s.signalStream("shell", false)
	}
	return nil
}

func stopProviderSession(tx *sql.Tx, session object, ts string) ([]string, error) {
	owners, err := codexSessionOwners(tx, rawString(session, "id"))
	if err != nil {
		return nil, err
	}
	session["status"], session["lastError"], session["updatedAt"] = "stopped", nil, ts
	delete(session, "startupPhase")
	delete(session, "extensionStatuses")
	change := threadChange{"provider-session.updated", ts, session, changeMeta(nil, nil, session["providerInstanceId"], session["driver"]), nil}
	for _, owner := range owners {
		if err := storeSystemThreadChange(tx, owner, change); err != nil {
			return nil, err
		}
	}
	return owners, nil
}
