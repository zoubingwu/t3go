package server

import (
	"fmt"
	"net/http"
	"time"
)

func (s *Server) guestView(thread object) object {
	share := asObject(thread["guestShare"])
	selection := asObject(thread["modelSelection"])
	s.mu.Lock()
	provider := s.providers.byID[rawString(selection, "instanceId")]
	s.mu.Unlock()
	model := object{"driver": nil, "name": selection["model"]}
	if provider != nil && provider["instanceId"] == selection["instanceId"] {
		model["driver"] = provider["driver"]
		models, _ := provider["models"].([]object)
		for _, m := range models {
			if m["slug"] == selection["model"] {
				for _, k := range []string{"name", "shortName", "subProvider"} {
					if v, ok := m[k]; ok {
						model[k] = v
					}
				}
				break
			}
		}
	}
	return object{"type": "view", "view": object{"shareId": share["id"], "title": thread["title"], "guestName": share["guestName"], "expiresAt": share["expiresAt"], "messages": share["messages"], "model": model}}
}

func (s *Server) guestLiveFrames(item object, share string) ([]object, bool) {
	event := asObject(item["event"])
	payload := asObject(event["payload"])
	thread := object{"type": "thread", "item": item}
	switch event["type"] {
	case "thread.archived", "thread.deleted":
		return []object{{"type": "ended"}}, true
	case "thread.metadata-updated", "thread.guest-share-updated", "thread.model-selection-updated", "thread.provider-switched":
		if asObject(payload["guestShare"])["id"] != share {
			return []object{{"type": "ended"}}, true
		}
		return []object{thread, s.guestView(payload)}, false
	case "turn-item.updated":
		payload = wireItem(payload)
		omitGuestFileText(payload)
		event["payload"] = payload
	case "context-handoff.updated":
		delete(payload, "history")
		delete(payload, "delivery")
		payload["summaryText"] = ""
	case "checkpoint.captured":
		event["payload"] = capCheckpoint(payload)
	}
	return []object{thread}, false
}

func (s *Server) guestStream(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	claims, reason := s.authorizeGuest(r.Context(), s.guestSessionToken(r), false)
	if reason != "" {
		guestError(w, reason)
		return
	}
	sub := &streamSubscription{topic: "thread/" + claims.Thread, wake: make(chan struct{}, 1)}
	s.mu.Lock()
	s.subs[sub] = struct{}{}
	s.mu.Unlock()
	defer func() { s.mu.Lock(); delete(s.subs, sub); s.mu.Unlock() }()
	snap, err := s.boundedSnapshot(claims.Thread, snapshotOptions{})
	if err != nil {
		guestError(w, "inactive")
		return
	}
	p := asObject(snap["projection"])
	t := asObject(p["thread"])
	share := asObject(t["guestShare"])
	if share["id"] != claims.Share || t["archivedAt"] != nil || t["deletedAt"] != nil || share["guestName"] == nil {
		guestError(w, "inactive")
		return
	}
	for _, item := range p["turnItems"].([]object) {
		omitGuestFileText(item)
	}
	for _, row := range p["visibleTurnItems"].([]object) {
		omitGuestFileText(asObject(row["item"]))
	}
	snap["kind"] = "snapshot"
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	if r.Method == "HEAD" {
		return
	}
	flush := http.NewResponseController(w).Flush
	send := func(frame object) bool {
		_, err := fmt.Fprintf(w, "data: %s\n\n", jsJSON(frame))
		return err == nil && flush() == nil
	}
	release := s.guestImages.open(claims.Share)
	defer release()
	for _, row := range p["visibleTurnItems"].([]object) {
		s.guestImages.remember(claims.Share, asObject(row["item"]))
	}
	if !send(s.guestView(t)) || !send(object{"type": "thread", "item": snap}) {
		return
	}
	expires, _ := time.Parse(time.RFC3339Nano, rawString(share, "expiresAt"))
	expiry := time.NewTimer(time.Until(expires))
	defer expiry.Stop()
	heartbeat := time.NewTicker(20 * time.Second)
	defer heartbeat.Stop()
	recheck := time.NewTicker(30 * time.Second)
	defer recheck.Stop()
	cursor := snap["snapshotSequence"].(int64)
	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.ctx.Done():
			return
		case <-expiry.C:
			send(object{"type": "ended"})
			return
		case <-heartbeat.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil || flush() != nil {
				return
			}
		case <-recheck.C:
			if !s.guestEnabled() || s.connectorHostname(r.Context()) != share["host"] {
				return
			}
		case <-sub.wake:
		}
		for {
			tx, err := s.exportReaders.BeginTx(r.Context(), nil)
			if err != nil {
				return
			}
			items, err := storedThreadEvents(tx, claims.Thread, cursor, false)
			tx.Rollback()
			if err != nil {
				return
			}
			for _, item := range items {
				cursor = item["sequence"].(int64)
				if e := asObject(item["event"]); e["type"] == "turn-item.updated" {
					s.guestImages.remember(claims.Share, asObject(e["payload"]))
				}
				frames, ended := s.guestLiveFrames(item, claims.Share)
				for _, frame := range frames {
					if !send(frame) {
						return
					}
				}
				if ended {
					return
				}
			}
			if len(items) < 128 {
				break
			}
		}
	}
}
