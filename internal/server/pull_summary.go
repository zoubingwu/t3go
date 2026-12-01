package server

import (
	"context"
	"math"
	"slices"
	"strings"
	"sync"
)

// Ordered by insertion. Replacing a summary or project epoch moves it to the end.
type pullCacheWindow[K comparable, V any] struct {
	values map[K]V
	order  []K
}

func (w *pullCacheWindow[K, V]) put(key K, v V, capacity int, move bool) (evicted V) {
	if w.values == nil {
		w.values = make(map[K]V)
	}
	if _, ok := w.values[key]; ok {
		if !move {
			w.values[key] = v
			return evicted
		}
		i := slices.Index(w.order, key)
		w.order = slices.Delete(w.order, i, i+1)
	} else if len(w.order) == capacity {
		first := w.order[0]
		evicted = w.values[first]
		delete(w.values, first)
		w.order = w.order[1:]
	}
	w.order = append(w.order, key)
	w.values[key] = v
	return evicted
}

type pullSummaryKey struct {
	scope, account, credential string
	epoch                      uint64
}

type pullSummaryCache struct {
	mu                     sync.Mutex
	next, projectFloor     uint64
	refs, projects, merged pullCacheWindow[string, uint64]
	states                 pullCacheWindow[string, object]
	held, details          pullCacheWindow[pullSummaryKey, object]
}

func (c *pullSummaryCache) invalidate(scope string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.next++
	if project, ok := strings.CutPrefix(scope, "project:"); ok {
		if oldest := c.projects.put(project, c.next, 2048, true); oldest != 0 {
			c.projectFloor = oldest
		}
	} else {
		c.refs.put(scope, c.next, 2048, false)
	}
}

func (c *pullSummaryCache) lookup(scope, project, account, credential string) (pullSummaryKey, object) {
	c.mu.Lock()
	defer c.mu.Unlock()
	epoch := c.projects.values[project]
	if epoch == 0 {
		epoch = c.projectFloor
	}
	if merged, ok := c.merged.values[scope]; ok {
		epoch = merged
	}
	key := pullSummaryKey{scope, account, credential, max(epoch, c.refs.values[scope])}
	return key, c.held.values[key]
}

func summaryObservation(v object) float64 {
	if at, ok := v["observedAt"].(float64); ok {
		return at
	}
	return math.Inf(-1)
}

func (c *pullSummaryCache) record(key pullSummaryKey, next object) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if supersedesPullReading(c.held.values[key], next) {
		c.held.put(key, next, 128, true)
	}
}

func supersedesPullReading(current, next object) bool {
	if current == nil {
		return true
	}
	if current["state"] == "merged" && next["state"] != "merged" {
		return false
	}
	a, b := str(current, "updatedAt"), str(next, "updatedAt")
	return b > a || (b == a && summaryObservation(next) >= summaryObservation(current))
}

func (s *Server) pullSummary(ctx context.Context, input object) (object, error) {
	r, err := s.pullRequestReader(ctx, "summary", input)
	if err != nil {
		return nil, err
	}
	return r.summary(ctx, input, true)
}

func (r githubDiscussionRequest) summary(ctx context.Context, ref object, interactive bool) (object, error) {
	cache := &r.server.pullRevisions.summaries
	key, held := cache.lookup(pullRefScope(r.route, ref["number"]), str(r.route.project, "id"), str(ref, "expectedAccountId"), r.providerKey())
	if ref["allowStale"] != false && held != nil && (interactive || held["state"] == "merged") {
		return held, nil
	}
	value, err := r.cachedSummary(ctx, ref)
	if err == nil {
		cache.record(key, value)
	}
	return value, err
}
