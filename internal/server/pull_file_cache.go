package server

import (
	"context"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
)

type pullMemoryResult[V any] struct {
	done     chan struct{}
	value    V
	err      error
	expires  time.Time
	canceled bool
}

type pullReadMemoryCache[K comparable, V any] struct {
	mu      sync.Mutex
	entries pullCacheWindow[K, *pullMemoryResult[V]]
}

// Cached reads reconstruct the repository name from a lower-case key. Project
// resolution restores the checkout's spelling when it owns the repository.
func (s *Server) cachedPullReader(ctx context.Context, operation string, input object) (githubDiscussionRequest, error) {
	ref := maps.Clone(input)
	ref["repository"] = strings.ToLower(rawString(input, "repository"))
	return s.pullRequestReader(ctx, operation, ref)
}

func (r githubDiscussionRequest) memoryCacheKey(input object) (pullSummaryKey, object) {
	scope := pullRefScope(r.route, input["number"])
	return r.server.pullRevisions.summaries.lookup(scope, str(r.route.project, "id"), str(input, "expectedAccountId"), r.providerKey())
}

func (c *pullReadMemoryCache[K, V]) get(ctx context.Context, key K, limit int, fetch func() (V, time.Duration, error)) (V, error) {
	for {
		c.mu.Lock()
		read := c.entries.values[key]
		if read != nil && (read.expires.IsZero() || time.Now().Before(read.expires)) {
			c.entries.put(key, read, limit, true)
			c.mu.Unlock()
			select {
			case <-ctx.Done():
				var zero V
				return zero, ctx.Err()
			case <-read.done:
				if read.canceled && ctx.Err() == nil {
					continue
				}
				return read.value, read.err
			}
		}
		read = &pullMemoryResult[V]{done: make(chan struct{})}
		c.entries.put(key, read, limit, true)
		c.mu.Unlock()
		var ttl time.Duration
		read.value, ttl, read.err = fetch()
		c.mu.Lock()
		read.canceled = ctx.Err() != nil
		read.expires = time.Now()
		if read.err == nil {
			read.expires = read.expires.Add(ttl)
		}
		close(read.done)
		c.mu.Unlock()
		return read.value, read.err
	}
}

func (c *pullReadMemoryCache[K, V]) remove(key K) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.entries.values[key]; ok {
		delete(c.entries.values, key)
		c.entries.order = slices.DeleteFunc(c.entries.order, func(k K) bool { return k == key })
	}
}

func (c *pullReadMemoryCache[K, V]) peek(key K) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if read := c.entries.values[key]; read != nil && time.Now().Before(read.expires) {
		return read.value, true
	}
	var zero V
	return zero, false
}

func (c *pullReadMemoryCache[K, V]) store(key K, v V, limit int, ttl time.Duration, onlyMissing bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if held := c.entries.values[key]; onlyMissing && held != nil && (held.expires.IsZero() || now.Before(held.expires)) {
		return
	}
	read := &pullMemoryResult[V]{value: v, expires: now.Add(ttl), done: make(chan struct{})}
	close(read.done)
	c.entries.put(key, read, limit, true)
}

func (r *pullRevisions) invalidateViewed(scope string) {
	c := &r.viewed
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries.order = slices.DeleteFunc(c.entries.order, func(key pullSummaryKey) bool {
		if scope != "" && key.scope != scope {
			return false
		}
		delete(c.entries.values, key)
		return true
	})
}

// GitHub returns at most five pages of file details. A repeated cursor discards
// that page. A fifth page with a new cursor still contributes its files.
func (r githubDiscussionRequest) pullFilePages(ctx context.Context, number any, query, provider string, visit func(string, object)) (bool, error) {
	if _, ok := r.server.github.quota.providerLease(r.providerKey(), false); !ok {
		return false, githubPROperationError(r.operation, provider, pausedGitHub(r.route.host))
	}
	vars := r.variables(number)
	for range 5 {
		page, err := r.graph(ctx, query, vars)
		if err != nil {
			return false, err
		}
		files := asObject(asObject(asObject(page["repository"])["pullRequest"])["files"])
		next := pageCursor(files)
		if next != "" && vars["after"] == next {
			return true, nil
		}
		for _, v := range arrayField(files, "nodes") {
			node := asObject(v)
			if path := rawString(node, "path"); path != "" {
				visit(path, node)
			}
		}
		if next == "" {
			return false, nil
		}
		vars["after"] = next
	}
	return true, nil
}
