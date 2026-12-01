package server

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

// An empty installation list is a signed-in account without access. A nil list means signed out.
type githubCoverage struct {
	owners       map[string]bool
	repositories map[string]bool
	unknown      bool
}

func (c githubCoverage) reach(repository string) string {
	if c.unknown {
		return "covered"
	}
	if c.owners == nil {
		return "signed-out"
	}
	repo := strings.ToLower(strings.Trim(repository, jsWhitespace))
	if strings.HasSuffix(repo, ".git/") {
		repo = strings.TrimSuffix(repo, ".git/")
	} else {
		repo = strings.TrimSuffix(repo, ".git")
	}
	parts := strings.FieldsFunc(repo, func(r rune) bool { return r == '/' || r == ':' })
	if len(parts) > 2 {
		parts = parts[len(parts)-2:]
	}
	owner := ""
	if len(parts) > 0 {
		owner = parts[0]
	}
	if c.owners[owner] || c.repositories[strings.Join(parts, "/")] {
		return "covered"
	}
	return "not-covered"
}

type githubInstallation struct {
	id, owner string
	all       bool
}

func readInstallations(items []any) ([]githubInstallation, bool) {
	out := make([]githubInstallation, 0, len(items))
	for _, v := range items {
		m := asObject(v)
		id, num := m["id"].(float64)
		selection, sel := m["repository_selection"].(string)
		account, present := m["account"]
		if !num || !sel || !present {
			return nil, false
		}
		if account == nil {
			continue
		}
		login, ok := asObject(account)["login"].(string)
		if !ok {
			return nil, false
		}
		n, _ := json.Marshal(id)
		out = append(out, githubInstallation{string(n), strings.ToLower(login), selection == "all"})
	}
	return out, true
}

func (s *Server) coveragePage(ctx context.Context, host, path, key string) (rows []any, state string) {
	token, failure := s.githubAppToken(ctx, host)
	if failure != nil {
		return nil, "unknown"
	}
	if token == "" {
		return nil, "signed-out"
	}
	value, failure := s.githubSend(ctx, host, token, path, nil, githubHTTPOptions{quota: githubQuotaReserve})
	if failure != nil {
		return nil, "unknown"
	}
	rows, ok := asObject(value)[key].([]any)
	if !ok {
		return nil, "unknown"
	}
	return rows, "ok"
}

func (s *Server) loadCoverage(ctx context.Context, host string) githubCoverage {
	var installs []githubInstallation
	for page := 1; page <= 10; page++ {
		rows, state := s.coveragePage(ctx, host, fmt.Sprintf("/user/installations?per_page=100&page=%d", page), "installations")
		if state != "ok" {
			return githubCoverage{unknown: state == "unknown"}
		}
		installations, ok := readInstallations(rows)
		if !ok {
			return githubCoverage{unknown: true}
		}
		installs = append(installs, installations...)
		if len(rows) < 100 {
			break
		}
	}
	result := githubCoverage{owners: map[string]bool{}, repositories: map[string]bool{}}
	for _, item := range installs {
		if item.all {
			result.owners[item.owner] = true
			continue
		}
		for page := 1; page <= 10; page++ {
			rows, state := s.coveragePage(ctx, host, fmt.Sprintf("/user/installations/%s/repositories?per_page=100&page=%d", item.id, page), "repositories")
			if state != "ok" {
				return githubCoverage{unknown: state == "unknown"}
			}
			for _, v := range rows {
				name, ok := asObject(v)["full_name"].(string)
				if !ok {
					return githubCoverage{unknown: true}
				}
				result.repositories[strings.ToLower(name)] = true
			}
			if len(rows) < 100 {
				break
			}
			if page == 10 {
				result.owners[item.owner] = true
			}
		}
	}
	return result
}

type coverageEntry struct {
	host    string
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	expires time.Time
	value   githubCoverage
}

type githubCoverageCache struct {
	mu      sync.Mutex
	entries []*coverageEntry
}

func (c *githubCoverageCache) invalidate(host string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = slices.DeleteFunc(c.entries, func(e *coverageEntry) bool { return e.host == host })
}

func (s *Server) githubCoverageFor(ctx context.Context, host string) githubCoverage {
	if s.githubAppClientID == "" {
		return githubCoverage{}
	}
	cache := &s.github.coverage
	cache.mu.Lock()
	var entry *coverageEntry
	for i, e := range cache.entries {
		if e.host != host {
			continue
		}
		cache.entries = slices.Delete(cache.entries, i, i+1)
		if e.expires.IsZero() || time.Now().Before(e.expires) {
			entry = e
		}
		break
	}
	if entry == nil {
		s.mu.Lock()
		if s.closing {
			s.mu.Unlock()
			cache.mu.Unlock()
			return githubCoverage{unknown: true}
		}
		s.jobs.Add(1)
		s.mu.Unlock()
		job, cancel := context.WithCancel(s.ctx)
		entry = &coverageEntry{host: host, done: make(chan struct{}), cancel: cancel}
		go func(e *coverageEntry) {
			defer s.jobs.Done()
			defer cancel()
			value := s.loadCoverage(job, host)
			cache.mu.Lock()
			defer cache.mu.Unlock()
			e.value = value
			ttl := 2 * time.Minute
			if value.unknown {
				ttl = 30 * time.Second
			}
			e.expires = time.Now().Add(ttl)
			close(e.done)
		}(entry)
	}
	cache.entries = append(cache.entries, entry)
	if len(cache.entries) > 8 {
		cache.entries = slices.Delete(cache.entries, 0, 1)
	}
	entry.waiters++
	cache.mu.Unlock()
	defer func() {
		cache.mu.Lock()
		defer cache.mu.Unlock()
		entry.waiters--
		if entry.waiters == 0 && entry.expires.IsZero() {
			cache.entries = slices.DeleteFunc(cache.entries, func(e *coverageEntry) bool { return e == entry })
			entry.cancel()
		}
	}()
	select {
	case <-ctx.Done():
		return githubCoverage{unknown: true}
	case <-entry.done:
		return entry.value
	}
}
