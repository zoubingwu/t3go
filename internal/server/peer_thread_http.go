package server

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

const peerThreadPath = "/api/links/thread/"

func (s *Server) peerThreadHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	refuse := func(status int, code string) { response(w, status, object{"error": code}) }
	if r.Header.Values("Origin") != nil {
		refuse(403, "origin_not_allowed")
		return
	}
	caller, expiry, err := s.mcpClientSession(r, mcpBearer(r))
	if err != nil {
		refuse(401, "unauthorized")
		return
	}
	if caller.Peer != 1 {
		refuse(403, "not_a_link_session")
		return
	}
	if !s.linksEnabled() {
		refuse(403, "linked_environments_off")
		return
	}
	query := r.URL.Query()
	id := query.Get("thread")
	if id == "" {
		refuse(400, "invalid_request")
		return
	}
	thread, err := s.mcpCallingThread(r.Context(), id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		refuse(500, "thread_read_failed")
		return
	}
	if thread == nil || thread["deletedAt"] != nil {
		refuse(404, "thread_not_found")
		return
	}
	var data object
	switch strings.TrimPrefix(r.URL.Path, peerThreadPath) {
	case "stream":
		s.servePeerThreadStream(w, r, id, expiry)
		return
	case "history":
		value := query.Get("cursor")
		if value == "" {
			refuse(400, "invalid_request")
			return
		}
		var cursor historyCursor
		cursor, err = decodeCursor(value)
		if err == nil {
			data, err = s.historyPage(id, cursor, "", "", false, false)
		}
	case "item":
		item := query.Get("item")
		if item == "" {
			refuse(400, "invalid_request")
			return
		}
		data, err = s.turnItem(object{"threadId": id, "itemId": item})
	}
	if err != nil {
		refuse(500, "thread_read_failed")
		return
	}
	w.Header().Set("T3-Link-Expires-At", expiry)
	response(w, 200, data)
}

func (s *Server) servePeerThreadStream(w http.ResponseWriter, r *http.Request, id, expiry string) {
	sub := &streamSubscription{topic: "thread/" + id, wake: make(chan struct{}, 1)}
	s.mu.Lock()
	s.subs[sub] = struct{}{}
	s.mu.Unlock()
	defer func() { s.mu.Lock(); delete(s.subs, sub); s.mu.Unlock() }()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("T3-Link-Expires-At", expiry)
	flush := http.NewResponseController(w).Flush
	heartbeat := time.NewTicker(20 * time.Second)
	defer heartbeat.Stop()
	recheck := time.NewTicker(30 * time.Second)
	defer recheck.Stop()
	var cursor int64
	refresh := true
	for {
		var items []object
		if !refresh {
			var handled bool
			var err error
			items, cursor, handled, err = s.threadDelta(id, cursor, false)
			if err != nil {
				return
			}
			refresh = !handled
		}
		if refresh {
			snap, err := s.boundedSnapshot(id, snapshotOptions{})
			if err != nil {
				return
			}
			cursor, _ = snap["snapshotSequence"].(int64)
			snap["kind"] = "snapshot"
			items = []object{snap}
		}
		for _, item := range items {
			if _, err := fmt.Fprintf(w, "data: %s\n\n", jsJSON(item)); err != nil {
				return
			}
		}
		if flush() != nil {
			return
		}
	wait:
		for {
			select {
			case <-r.Context().Done():
				return
			case <-s.ctx.Done():
				return
			case <-heartbeat.C:
				if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil || flush() != nil {
					return
				}
			case <-recheck.C:
				if _, _, err := s.mcpClientSession(r, mcpBearer(r)); err != nil || !s.linksEnabled() {
					return
				}
			case <-sub.wake:
				s.mu.Lock()
				refresh, sub.refresh = sub.refresh, false
				s.mu.Unlock()
				break wait
			}
		}
	}
}
