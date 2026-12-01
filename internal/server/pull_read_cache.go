package server

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf16"
)

type pullReadFlight struct {
	done     chan struct{}
	payload  string
	err      error
	canceled bool
}

type pullReadValue struct {
	Payload   *string  `json:"payload"`
	ExpiresAt *float64 `json:"expiresAt"`
	Revision  string   `json:"revision"`
}

func pullStripe(scope string) uint32 {
	var h uint32 = 5381
	units := utf16.Encode([]rune(scope))
	for i := len(units) - 1; i >= 0; i-- {
		h = h*33 ^ uint32(units[i])
	}
	return h % 64
}

func (c *pullRevisions) revision(dir, project, ref string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.disabled {
		return "", false
	}
	if c.current == nil {
		v, err := loadPullRevisions(filepath.Join(dir, "revisions"))
		if err != nil {
			return "", false
		}
		c.current = v
	}
	now := float64(time.Now().UnixMilli())
	part := func(scope string) string {
		if v := c.current[scope]; v.ExpiresAt > now {
			return v.Revision
		}
		return ""
	}
	return part(project) + ":" + part(ref), true
}

// Read the Effect persistence envelope, including entries written before revisions were added.
func readPullEntry(path, revision string) (value pullReadValue, hit, writable bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return value, false, errors.Is(err, os.ErrNotExist)
	}
	if !json.Valid(raw) {
		return value, false, false
	}
	var pair []json.RawMessage
	if json.Unmarshal(raw, &pair) != nil || len(pair) < 2 {
		return value, false, true
	}
	var expiry *float64
	if json.Unmarshal(pair[1], &expiry) != nil {
		return value, false, true
	}
	if expiry != nil && *expiry <= float64(time.Now().UnixMilli()) {
		_ = os.Remove(path)
		return value, false, true
	}
	var exit struct {
		Tag   string        `json:"_tag"`
		Value pullReadValue `json:"value"`
	}
	if json.Unmarshal(pair[0], &exit) != nil || exit.Tag != "Success" || exit.Value.Payload == nil || exit.Value.ExpiresAt == nil {
		return value, false, true
	}
	stored := strings.Split(exit.Value.Revision, ":")
	for i, part := range strings.Split(revision, ":") {
		if part != "" && (i >= len(stored) || stored[i] != part) {
			_ = os.Remove(path)
			return value, false, true
		}
	}
	return exit.Value, true, true
}

func (c *pullRevisions) loadEntry(path, key, revision string, lookup func() (string, error)) (string, error) {
	if c.memoryOnly {
		payload, err := lookup()
		if err == nil {
			c.hot.put(key, payload, time.Minute)
		}
		return payload, err
	}
	c.disk.Lock()
	entry, ok, writable := readPullEntry(path, revision)
	c.disk.Unlock()
	if ok {
		ttl := time.Until(time.UnixMilli(int64(*entry.ExpiresAt)))
		if ttl > 0 {
			c.hot.put(key, *entry.Payload, ttl)
		}
		return *entry.Payload, nil
	}
	payload, err := lookup()
	if err != nil || !writable {
		return payload, err
	}
	expires := time.Now().Add(time.Minute)
	deadline := float64(expires.UnixMilli())
	value := pullReadValue{&payload, &deadline, revision}
	data, err := json.Marshal([]any{object{"_tag": "Success", "value": value}, value.ExpiresAt})
	c.disk.Lock()
	defer c.disk.Unlock()
	if err == nil && writeFileAtomically(path, data, 0) == nil {
		c.hot.put(key, payload, time.Until(expires))
	}
	return payload, nil
}

func (s *Server) cachedPullRead(ctx context.Context, name, project, ref string, lookup func() (string, error)) (string, error) {
	c := &s.pullRevisions
	dir := filepath.Join(s.Base, "caches", "pull-requests")
	c.open(dir)
	select {
	case c.slots <- struct{}{}:
		defer func() { <-c.slots }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	a, b := pullStripe(project), pullStripe(ref)
	if a > b {
		a, b = b, a
	}
	c.stripes[a].RLock()
	defer c.stripes[a].RUnlock()
	if a != b {
		c.stripes[b].RLock()
		defer c.stripes[b].RUnlock()
	}
	revision, enabled := c.revision(dir, project, ref)
	if !enabled {
		return lookup()
	}
	key := name + ":" + revision
	for {
		c.mu.Lock()
		if hit := c.hot.get(key); hit != "" {
			c.mu.Unlock()
			return hit, nil
		}
		if flight := c.pending[key]; flight != nil {
			c.mu.Unlock()
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-flight.done:
				if flight.canceled && ctx.Err() == nil {
					continue
				}
				return flight.payload, flight.err
			}
		}
		flight := &pullReadFlight{done: make(chan struct{})}
		if c.pending == nil {
			c.pending = make(map[string]*pullReadFlight)
		}
		c.pending[key] = flight
		c.mu.Unlock()
		flight.payload, flight.err = c.loadEntry(filepath.Join(dir, "pr-v2%3A"+name), key, revision, lookup)
		flight.canceled = ctx.Err() != nil
		c.mu.Lock()
		delete(c.pending, key)
		close(flight.done)
		c.mu.Unlock()
		return flight.payload, flight.err
	}
}

func (s *Server) prunePullCache() {
	dir := filepath.Join(s.Base, "caches", "pull-requests")
	s.pullRevisions.open(dir)
	if s.pullRevisions.memoryOnly {
		return
	}
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		files, _ := os.ReadDir(dir)
		cutoff := time.Now().Add(-24 * time.Hour)
		for _, entry := range files {
			if !pullCacheEntryName.MatchString(entry.Name()) || entry.IsDir() {
				continue
			}
			path := filepath.Join(dir, entry.Name())
			s.pullRevisions.disk.Lock()
			if stat, err := os.Lstat(path); err == nil && stat.Mode().IsRegular() && stat.ModTime().Before(cutoff) {
				_ = os.Remove(path)
			}
			s.pullRevisions.disk.Unlock()
		}
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
