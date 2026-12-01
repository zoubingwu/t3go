package server

import (
	"context"
	"slices"
	"sync"
	"time"
)

type pullDiffKey struct {
	ref                                 pullSummaryKey
	host, cursor, path, commit, updated string
}

type pullDiffSnapshot struct {
	value object
	at    time.Time
	size  int
}

type pullDiffCache struct {
	active pullReadMemoryCache[pullDiffKey, pullDiffSnapshot]
	mu     sync.Mutex
	paths  pullReadMemoryCache[pullDiffKey, pullDiffPaths]
	stale  pullCacheWindow[pullDiffKey, pullDiffSnapshot]
}

func (c *pullDiffCache) read(ctx context.Context, key pullDiffKey, fetch func(context.Context) (object, error)) (pullDiffSnapshot, error) {
	snap, err := c.active.get(ctx, key, 128, func() (pullDiffSnapshot, time.Duration, error) {
		started := time.Now()
		v, err := fetch(ctx)
		if err != nil {
			return pullDiffSnapshot{}, 0, err
		}
		ttl := time.Minute
		if key.commit != "" {
			ttl = 10 * time.Minute
		}
		units := jsLength(rawString(v, "patch"))
		if escaped, ok := v["patch"].(escapedDiffPatch); ok {
			units = escaped.units
		}
		if key.path == "" {
			c.recordPaths(key, v, started)
		}
		return pullDiffSnapshot{value: v, at: started, size: 2 * units}, max(0, ttl-time.Since(started)), nil
	})
	if err != nil {
		return snap, err
	}
	c.active.mu.Lock()
	trimDiffs(&c.active.entries, func(r *pullMemoryResult[pullDiffSnapshot]) int {
		if r.expires.IsZero() {
			return 0
		}
		return r.value.size
	})
	c.active.mu.Unlock()
	return snap, nil
}

func (c *pullDiffCache) serve(ctx, serverCtx context.Context, key pullDiffKey, fetch func(context.Context) (object, error)) (object, error) {
	read := func(ctx context.Context) (object, error) {
		snap, err := c.read(ctx, key, fetch)
		if err != nil {
			return nil, err
		}
		snap.at = time.Now()
		c.mu.Lock()
		c.stale.put(key, snap, 128, true)
		trimDiffs(&c.stale, func(s pullDiffSnapshot) int { return s.size })
		c.mu.Unlock()
		return snap.value, nil
	}
	c.mu.Lock()
	held, ok := c.stale.values[key]
	c.mu.Unlock()
	if ok && time.Since(held.at) <= 10*time.Minute {
		go func() { _, _ = read(serverCtx) }()
		return held.value, nil
	}
	return read(ctx)
}

func trimDiffs[V any](entries *pullCacheWindow[pullDiffKey, V], size func(V) int) {
	remaining := 32 << 20
	for i := len(entries.order) - 1; i >= 0; i-- {
		key := entries.order[i]
		n := size(entries.values[key])
		if n <= remaining {
			remaining -= n
			continue
		}
		delete(entries.values, key)
		entries.order = slices.Delete(entries.order, i, i+1)
	}
}
