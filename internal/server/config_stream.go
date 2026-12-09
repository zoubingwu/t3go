package server

import (
	"context"
	"maps"
)

// Four pending catalogs can be in the upstream merged configuration stream.
// The theme publisher retains the latest additional catalog for a slow reader.
const pendingThemeCatalogs = 5

type configSubscription struct {
	themes       bool
	usageLimits  bool
	ready        chan struct{}
	events       []object
	queuedThemes int
}

func isThemeEvent(e object) bool { return e["type"] == "environmentThemesUpdated" }

func (s *Server) publishConfig(event object) {
	if event["type"] == "settingsUpdated" {
		s.requestStorageRetention()
	}
	if event["type"] == "settingsUpdated" {
		select {
		case s.providers.changed <- struct{}{}:
		default:
		}
		select {
		case s.workflows.settingsChanged <- struct{}{}:
		default:
		}
		s.settlement.update(asObject(asObject(event["payload"])["settings"]))
		select {
		case s.usageLimitsWake <- struct{}{}:
		default:
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for q := range s.configSubs {
		if event["type"] == "usageLimitSourcesUpdated" && !q.usageLimits {
			continue
		}
		if isThemeEvent(event) {
			if !q.themes {
				continue
			}
			if q.queuedThemes >= pendingThemeCatalogs {
				// Keep other configuration events in their original arrival order.
				for i := len(q.events) - 1; i >= 0; i-- {
					if isThemeEvent(q.events[i]) {
						q.events = append(q.events[:i], q.events[i+1:]...)
						break
					}
				}
			} else {
				q.queuedThemes++
			}
		}
		q.events = append(q.events, event)
		select {
		case q.ready <- struct{}{}:
		default:
		}
	}
}

func (c *socket) config() (object, error) {
	cfg, err := c.Server.config()
	if err == nil {
		if !c.httpUsageLimitSources && cfg["usageLimitSources"] != nil {
			cfg["usageLimitSources"] = c.visibleUsageLimitSnapshots(providerRows(cfg["usageLimitSources"]))
		}
		cfg["settings"] = c.clientSettings(asObject(cfg["settings"]))
	}
	return cfg, err
}

func (c *socket) streamConfig(ctx context.Context, f rpcFrame, acks <-chan struct{}) {
	if !c.allowed(f.ID, "orchestration:read") {
		return
	}
	q := &configSubscription{themes: f.Payload["environmentThemes"] == true, usageLimits: f.Payload["usageLimitSources"] == true, ready: make(chan struct{}, 1)}
	if q.themes {
		c.themes.mu.Lock()
		c.refreshThemesLocked()
		q.events = []object{themeEvent(c.themes.themes)}
		q.queuedThemes = 1
		q.ready <- struct{}{}
	}
	c.mu.Lock()
	if c.configSubs == nil {
		c.configSubs = map[*configSubscription]bool{}
	}
	c.configSubs[q] = true
	c.mu.Unlock()
	if q.themes {
		c.themes.mu.Unlock()
	}
	defer func() { c.mu.Lock(); delete(c.configSubs, q); c.mu.Unlock() }()
	var event object
	var previous []object
	var label string
	var window chunkWindow
	for {
		if event == nil || event["type"] == "settingsUpdated" && label != c.environmentLabel() {
			snapshot, err := c.config()
			if err != nil {
				c.failError(f.ID, err)
				return
			}
			previous = providerReply(providerRows(snapshot["providers"]), f.Payload, true)
			label = rawString(asObject(snapshot["environment"]), "label")
			snapshot["providers"] = previous
			event = object{"version": 1, "type": "snapshot", "config": snapshot}
		} else if event["type"] == "providerStatuses" {
			next := providerReply(providerRows(asObject(event["payload"])["providers"]), f.Payload, true)
			kind, rows := "providerStatuses", next
			if f.Payload["providerStatusDeltas"] == true {
				kind, rows = "providerStatusDeltas", providerDeltas(previous, next)
			}
			previous = next
			event = object{"version": 1, "type": kind, "payload": object{"providers": rows}}
		}
		if event["type"] == "usageLimitSourcesUpdated" && !c.httpUsageLimitSources {
			event = object{"version": 1, "type": "usageLimitSourcesUpdated", "payload": object{"sources": c.visibleUsageLimitSnapshots(providerRows(asObject(event["payload"])["sources"]))}}
		}
		if event["type"] == "settingsUpdated" && (!c.secretReferences || !c.httpUsageLimitSources) {
			payload := maps.Clone(asObject(event["payload"]))
			payload["settings"] = c.clientSettings(asObject(payload["settings"]))
			event = maps.Clone(event)
			event["payload"] = payload
		}
		if !window.acquire(ctx, acks) || c.write(object{"_tag": "Chunk", "requestId": f.ID, "values": []object{event}}) != nil {
			return
		}
		for {
			c.mu.Lock()
			if len(q.events) > 0 {
				event = q.events[0]
				q.events[0] = nil
				q.events = q.events[1:]
				if isThemeEvent(event) {
					q.queuedThemes--
				}
				c.mu.Unlock()
				break
			}
			c.mu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-q.ready:
			}
		}
	}
}

func (c *socket) visibleUsageLimitSnapshots(rows []object) []object {
	out := []object{}
	for _, row := range rows {
		if c.httpUsageLimitSources || row["kind"] == "cliproxy" {
			out = append(out, row)
		}
	}
	return out
}
