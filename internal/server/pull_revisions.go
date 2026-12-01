package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

// Upstream shares these scope revisions with the on-disk PR read cache.
type pullRevisions struct {
	listing         atomic.Uint64
	lists           pullListingCache
	stats           pullStatsCache
	summaries       pullSummaryCache
	breakdowns      pullReadMemoryCache[pullSummaryKey, pullBreakdown]
	viewed          pullReadMemoryCache[pullSummaryKey, object]
	diffs           pullDiffCache
	activities      pullReadMemoryCache[pullSummaryKey, object]
	checks, details pullReadMemoryCache[pullSummaryKey, object]
	previews        pullReadMemoryCache[pullSummaryKey, object]
	init            sync.Once
	memoryOnly      bool
	slots           chan struct{}
	mu              sync.Mutex
	current         map[string]pullRevision
	disabled        bool
	disk            sync.Mutex
	stripes         [64]sync.RWMutex
	hot             readCacheEntries
	pending         map[string]*pullReadFlight
}

type pullRevision struct {
	Revision  string  `json:"revision"`
	ExpiresAt float64 `json:"expiresAt"`
}

var pullCacheEntryName = regexp.MustCompile(`^pr-v2(?:%3A)?[a-f0-9]{64}$`)

func loadPullRevisions(path string) (map[string]pullRevision, error) {
	current := make(map[string]pullRevision)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return current, nil
	}
	if err != nil {
		return nil, err
	}
	var values map[string]object
	valid := json.Unmarshal(data, &values) == nil && values != nil
	for key, entry := range values {
		rev, ok := entry["revision"].(string)
		expires, finite := entry["expiresAt"].(float64)
		if !ok || !finite {
			valid = false
			break
		}
		current[key] = pullRevision{rev, expires}
	}
	if valid {
		return current, nil
	}
	// File cache keys are flat. Entries written with unreadable revisions are stale.
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if !entry.IsDir() && pullCacheEntryName.MatchString(entry.Name()) {
			if err := os.Remove(filepath.Join(filepath.Dir(path), entry.Name())); err != nil {
				return nil, err
			}
		}
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return make(map[string]pullRevision), nil
}

func (c *pullRevisions) open(dir string) {
	c.init.Do(func() {
		c.slots = make(chan struct{}, 512)
		if _, err := os.Stat(dir); err != nil && os.MkdirAll(dir, 0777) != nil {
			c.memoryOnly = true
			c.current = make(map[string]pullRevision)
			fmt.Fprintln(os.Stderr, "PR cache directory unavailable; using memory cache")
		}
	})
}

func (s *Server) invalidatePullScope(scope string) {
	cache := &s.pullRevisions
	dir := filepath.Join(s.Base, "caches", "pull-requests")
	cache.open(dir)
	stripe := &cache.stripes[pullStripe(scope)]
	stripe.Lock()
	defer stripe.Unlock()
	defer cache.summaries.invalidate(scope)
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.disabled {
		return
	}
	path := filepath.Join(dir, "revisions")
	if cache.current == nil {
		var err error
		cache.current, err = loadPullRevisions(path)
		if err != nil {
			cache.disabled = true
			fmt.Fprintln(os.Stderr, "PR cache disabled after clearing failed")
			return
		}
	}
	now := float64(time.Now().UnixMilli())
	for key, value := range cache.current {
		if value.ExpiresAt <= now {
			delete(cache.current, key)
		}
	}
	cache.current[scope] = pullRevision{uuid.NewString(), now + 60_000}
	if cache.memoryOnly {
		return
	}
	data, err := json.Marshal(cache.current)
	if err == nil {
		err = writeFileAtomically(path, data, 0)
	}
	if err != nil {
		cache.disabled = true
		fmt.Fprintln(os.Stderr, "PR cache disabled after clearing failed")
		cache.current = nil
	}
}

func pullRefScope(route githubProjectRoute, number any) string {
	return jsJSON([]any{route.project["id"], strings.ToLower(route.host), strings.ToLower(route.repository), number})
}
