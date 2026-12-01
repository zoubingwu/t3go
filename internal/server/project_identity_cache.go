package server

import (
	"context"
	"sync"
	"time"
)

const identityCapacity = 512

// All operations on this bounded map run under its owner's lock.
type identityEntries[K comparable, V any] map[K]*identityEntry[V]
type identityEntry[V any] struct {
	value       V
	used, until time.Time
	ready       chan struct{}
}

func (entries identityEntries[K, V]) insert(key K, val *identityEntry[V]) {
	if _, exists := entries[key]; !exists && len(entries) >= identityCapacity {
		var oldest K
		var t time.Time
		for k, v := range entries {
			if t.IsZero() || v.used.Before(t) {
				oldest, t = k, v.used
			}
		}
		delete(entries, oldest)
	}
	entries[key] = val
}

type identityMemo[K comparable, V any] struct {
	mu      sync.Mutex
	entries identityEntries[K, V]
}

func (m *identityMemo[K, V]) get(ctx context.Context, key K, refresh bool, load func() (V, bool)) V {
	m.mu.Lock()
	now := time.Now()
	if e := m.entries[key]; !refresh && e != nil && (e.ready != nil || now.Before(e.until)) {
		e.used = now
		wait := e.ready
		if wait == nil {
			value := e.value
			m.mu.Unlock()
			return value
		}
		m.mu.Unlock()
		select {
		case <-wait:
			return e.value
		case <-ctx.Done():
			var zero V
			return zero
		}
	}
	e := &identityEntry[V]{used: now, ready: make(chan struct{})}
	if m.entries == nil {
		m.entries = make(identityEntries[K, V])
	}
	m.entries.insert(key, e)
	m.mu.Unlock()
	value, ok := load()
	ttl := time.Minute
	if ok {
		ttl *= 15
	}
	m.mu.Lock()
	e.value, e.until = value, time.Now().Add(ttl)
	if ctx.Err() != nil && m.entries[key] == e {
		delete(m.entries, key)
	}
	close(e.ready)
	e.ready = nil
	m.mu.Unlock()
	return value
}

type identityTask struct {
	cwd   string
	entry *identityEntry[object]
}
type projectIdentities struct {
	roots   identityMemo[string, identityRoot]
	repos   identityMemo[identityRoot, object]
	mu      sync.Mutex
	visible identityEntries[string, object]
	last    identityEntries[string, object]
	queue   chan identityTask
}

func (s *Server) resolveIdentity(ctx context.Context, cwd string, refresh bool) object {
	r := s.identities.roots.get(ctx, cwd, refresh, func() (identityRoot, bool) {
		root := findIdentityRoot(ctx, cwd)
		return root, root.path != ""
	})
	if r.path == "" || ctx.Err() != nil {
		return nil
	}
	return s.identities.repos.get(ctx, r, refresh, func() (object, bool) {
		value := s.readRepositoryIdentity(ctx, r)
		return value, value != nil
	})
}

func (s *Server) startIdentityWorkers() {
	p := &s.identities
	p.visible, p.last = make(identityEntries[string, object]), make(identityEntries[string, object])
	p.queue = make(chan identityTask, identityCapacity)
	for range 4 {
		s.jobs.Go(func() {
			for {
				select {
				case <-s.ctx.Done():
					return
				case task := <-p.queue:
					if s.ctx.Err() != nil {
						return
					}
					value := s.resolveIdentity(s.ctx, task.cwd, false)
					p.mu.Lock()
					if p.visible[task.cwd] == task.entry {
						task.entry.value, task.entry.until = value, time.Now().Add(time.Minute)
						if value == nil {
							delete(p.last, task.cwd)
						} else {
							p.last.insert(task.cwd, &identityEntry[object]{value: value, used: time.Now()})
						}
						s.signalIdentity(identityChange{task.cwd, value})
					}
					close(task.entry.ready)
					task.entry.ready = nil
					p.mu.Unlock()
				}
			}
		})
	}
}

func (p *projectIdentities) invalidate(roots ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, root := range roots {
		delete(p.visible, root)
		delete(p.last, root)
	}
}

func (p *projectIdentities) available(cwd string, request bool) (object, bool) {
	if p.queue == nil || cwd == "" {
		return nil, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	e := p.visible[cwd]
	if e != nil {
		e.used = now
		if now.Before(e.until) {
			return e.value, true
		}
	}
	if request && (e == nil || !e.until.IsZero()) {
		entry := &identityEntry[object]{used: now, ready: make(chan struct{})}
		select {
		case p.queue <- identityTask{cwd, entry}:
			p.visible.insert(cwd, entry)
		default:
		}
	}
	if last := p.last[cwd]; last != nil {
		return last.value, false
	}
	return nil, false
}

// A paged project read waits for the same lookup that populates subsequent shell reads.
func (s *Server) projectPageIdentity(ctx context.Context, root string) object {
	p := &s.identities
	for {
		if value, ready := p.available(root, true); ready || value != nil {
			return value
		}
		p.mu.Lock()
		e := p.visible[root]
		if e == nil || e.ready == nil {
			if e != nil && time.Now().Before(e.until) {
				value := e.value
				p.mu.Unlock()
				return value
			}
			p.mu.Unlock()
			return s.resolveIdentity(ctx, root, false)
		}
		pending := e.ready
		p.mu.Unlock()
		select {
		case <-pending:
		case <-ctx.Done():
			return nil
		case <-s.ctx.Done():
			return nil
		}
	}
}

func (s *Server) enrichProject(p object) bool {
	root := rawString(p, "workspaceRoot")
	v, resolved := s.identities.available(root, p["deletedAt"] == nil)
	p["repositoryIdentity"] = v
	return resolved
}

type turnIdentityRefresh struct{ cancel context.CancelFunc }

func (s *Server) refreshIdentityAfterTurn(project string) {
	if project == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return
	}
	if s.identityRefreshes == nil {
		s.identityRefreshes = make(map[string]*turnIdentityRefresh)
	}
	if old := s.identityRefreshes[project]; old != nil {
		old.cancel()
	}
	ctx, cancel := context.WithCancel(s.ctx)
	job := &turnIdentityRefresh{cancel}
	s.identityRefreshes[project] = job
	s.jobs.Go(func() {
		defer func() {
			cancel()
			s.mu.Lock()
			if s.identityRefreshes[project] == job {
				delete(s.identityRefreshes, project)
			}
			s.mu.Unlock()
		}()
		var cwd string
		if err := s.exportReaders.QueryRowContext(ctx, "SELECT workspace_root FROM projection_projects WHERE project_id=? AND deleted_at IS NULL", project).Scan(&cwd); err != nil {
			return
		}
		if v, ready := s.identities.available(cwd, false); v != nil || (!ready && s.resolveIdentity(ctx, cwd, false) != nil) {
			return
		}
		if ctx.Err() != nil || s.resolveIdentity(ctx, cwd, true) == nil || ctx.Err() != nil {
			return
		}
		s.identities.invalidate(cwd)
		s.identities.available(cwd, true)
	})
}
