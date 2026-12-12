package server

import (
	"maps"
	"time"
)

type clientActivityLease struct {
	updated, expires     time.Time
	foreground, lowPower bool
	providers            []string
}

func (c *socket) reportClientActivity(input object) {
	ttl := 45 * time.Second
	if ms, ok := input["ttlMs"].(float64); ok {
		ttl = time.Duration(max(1000, min(ms, 120000))) * time.Millisecond
	}
	id := str(input, "clientId")
	t := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.activity == nil {
		c.activity = map[string]clientActivityLease{}
	}
	maps.DeleteFunc(c.activity, func(_ string, l clientActivityLease) bool { return !l.expires.After(t) })
	if _, known := c.activity[id]; !known && len(c.activity) >= 16 {
		var oldest string
		for key, l := range c.activity {
			if oldest == "" || l.updated.Before(c.activity[oldest].updated) {
				oldest = key
			}
		}
		delete(c.activity, oldest)
	}
	lease := clientActivityLease{
		updated: t, expires: t.Add(ttl),
		foreground: input["visible"] == true && (input["focused"] == true || input["recentlyInteracted"] == true),
		lowPower:   input["lowPowerMode"] == "true",
	}
	for _, scope := range providerRows(input["scopes"]) {
		if scope["type"] == "provider-status" {
			lease.providers = append(lease.providers, rawString(scope, "instanceId"))
		}
	}
	c.activity[id] = lease
}

// An empty instance ID requests status for all enabled providers.
func (s *Server) providerDemand(performance, pauseLowPower bool) map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	ids := map[string]bool{}
	for _, connections := range s.connections {
		for c := range connections {
			for _, lease := range c.activity {
				if !lease.expires.After(now) || (!performance && !lease.foreground) || (pauseLowPower && lease.lowPower) {
					continue
				}
				for _, id := range lease.providers {
					ids[id] = true
				}
			}
		}
	}
	return ids
}

func (s *Server) hasForegroundClient() bool {
	t := time.Now()
	s.mu.Lock()
	lowPower, foreground := false, false
	for _, connections := range s.connections {
		for c := range connections {
			for _, l := range c.activity {
				if !l.foreground || !l.expires.After(t) {
					continue
				}
				if l.lowPower {
					lowPower = true
				} else {
					foreground = true
				}
			}
		}
	}
	s.mu.Unlock()
	if foreground || !lowPower {
		return foreground
	}
	raw, err := s.settings()
	if err != nil {
		return false
	}
	_, values := backgroundSelectionFrom(asObject(raw["backgroundActivity"])).normalized()
	return values["pauseWhenClientLowPower"] != true
}
