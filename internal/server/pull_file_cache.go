package server

import (
	"context"
	"slices"
	"sync"
	"time"
)

type pullFileRead[V any] struct {
	done     chan struct{}
	value    V
	err      error
	expires  time.Time
	canceled bool
}

type pullFileCache[V any] struct {
	mu      sync.Mutex
	entries pullCacheWindow[pullSummaryKey, *pullFileRead[V]]
}

func (r githubDiscussionRequest) fileCacheKey(input object) (pullSummaryKey, object) {
	scope := pullRefScope(r.route, input["number"])
	return r.server.pullRevisions.summaries.lookup(scope, str(r.route.project, "id"), str(input, "expectedAccountId"), r.providerKey())
}

func (c *pullFileCache[V]) get(ctx context.Context, key pullSummaryKey, ttl time.Duration, fetch func() (V, error)) (V, error) {
	for {
		c.mu.Lock()
		read := c.entries.values[key]
		if read != nil && (read.expires.IsZero() || time.Now().Before(read.expires)) {
			c.entries.put(key, read, 128, true)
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
		read = &pullFileRead[V]{done: make(chan struct{})}
		c.entries.put(key, read, 128, true)
		c.mu.Unlock()
		read.value, read.err = fetch()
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

func (c *pullFileCache[V]) invalidate(scope string) {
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
