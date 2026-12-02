package server

import (
	"maps"
	"time"
)

type clientActivityLease struct {
	updated, expires     time.Time
	foreground, lowPower bool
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
	c.activity[id] = clientActivityLease{t, t.Add(ttl), input["visible"] == true && (input["focused"] == true || input["recentlyInteracted"] == true), input["lowPowerMode"] == "true"}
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
