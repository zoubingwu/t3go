package server

import (
	"context"
	"path/filepath"
	"strings"
	"sync"

	"github.com/fsnotify/fsnotify"
)

type branchStatus struct {
	name string
	repo bool
}

func (b branchStatus) wire() object {
	var name any
	if b.name != "" {
		name = b.name
	}
	return object{"refName": name, "isRepo": b.repo}
}

type branchUpdates struct {
	ready   chan struct{}
	pending []branchStatus
}

type branchWatch struct {
	cwd     string
	mu      sync.Mutex
	subs    map[*branchUpdates]bool
	last    branchStatus
	watcher *fsnotify.Watcher
}

func canonicalBranchPath(cwd string) string {
	if physical, err := filepath.EvalSymlinks(absDir(cwd)); err == nil {
		return physical
	}
	return cwd
}

func (w *branchWatch) read(ctx context.Context) branchStatus {
	if gitRead(ctx, w.cwd, "rev-parse", "--is-inside-work-tree") != "true" {
		return branchStatus{}
	}
	head := gitRead(ctx, w.cwd, "symbolic-ref", "--quiet", "HEAD")
	name := strings.TrimPrefix(strings.Trim(head, refWhitespace), "refs/heads/")
	return branchStatus{name, name != "" || gitRead(ctx, w.cwd, "rev-parse", "--show-toplevel") != ""}
}

func (q *branchUpdates) push(b branchStatus) {
	q.pending = append(q.pending, b)
	select {
	case q.ready <- struct{}{}:
	default:
	}
}

func (w *branchWatch) refresh(ctx context.Context) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.publish(w.read(ctx))
}

func (w *branchWatch) publish(value branchStatus) {
	if w.last == value {
		return
	}
	w.last = value
	for q := range w.subs {
		q.push(value)
	}
}

func (w *branchWatch) listen(ctx context.Context, watcher *fsnotify.Watcher, head string) {
	for {
		select {
		case <-ctx.Done():
			return
		case _, open := <-watcher.Errors:
			if !open {
				return
			}
		case ev, open := <-watcher.Events:
			if !open {
				return
			}
			if ev.Name == head || filepath.Base(ev.Name) == "index" || ev.Name == filepath.Dir(head) {
				w.refresh(ctx)
			}
		}
	}
}

func (s *Server) followBranch(cwd string) (*branchWatch, *branchUpdates, func()) {
	key := canonicalBranchPath(cwd)
	b := &s.branches
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.watches == nil {
		b.watches = map[string]*branchWatch{}
	}
	w := b.watches[key]
	if w == nil {
		w = &branchWatch{cwd: key, subs: map[*branchUpdates]bool{}}
		b.watches[key] = w
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.watcher == nil {
		head := gitRead(s.ctx, key, "rev-parse", "--path-format=absolute", "--git-path", "HEAD")
		if head != "" {
			if watcher, e := fsnotify.NewWatcher(); e == nil {
				if watcher.Add(filepath.Dir(head)) == nil {
					w.watcher = watcher
					go w.listen(s.ctx, watcher, head)
				} else {
					watcher.Close()
				}
			}
		}
	}
	q := &branchUpdates{ready: make(chan struct{}, 1)}
	w.publish(w.read(s.ctx))
	w.subs[q] = true
	q.push(w.last)
	return w, q, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		w.mu.Lock()
		defer w.mu.Unlock()
		delete(w.subs, q)
		if len(w.subs) == 0 {
			delete(b.watches, key)
			if w.watcher != nil {
				w.watcher.Close()
			}
		}
	}
}

func (s *Server) refreshBranch(cwd string) {
	key := canonicalBranchPath(cwd)
	s.branches.mu.Lock()
	w := s.branches.watches[key]
	s.branches.mu.Unlock()
	if w != nil {
		w.refresh(s.ctx)
	}
}

func (c *socket) streamBranch(ctx context.Context, f rpcFrame, acks <-chan struct{}) {
	if !c.allowed(f.ID, "orchestration:read") {
		return
	}
	w, q, release := c.followBranch(f.git.cwd)
	defer release()
	for {
		select {
		case <-ctx.Done():
			return
		case <-q.ready:
		}
		w.mu.Lock()
		batch := q.pending
		q.pending = nil
		w.mu.Unlock()
		values := make([]object, len(batch))
		for i, v := range batch {
			values[i] = v.wire()
		}
		if len(values) == 0 {
			continue
		}
		if c.write(object{"_tag": "Chunk", "requestId": f.ID, "values": values}) != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-acks:
		}
	}
}
