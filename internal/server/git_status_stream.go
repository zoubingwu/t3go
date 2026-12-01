package server

import (
	"container/list"
	"context"
	"errors"
	"maps"
	"path/filepath"
	"reflect"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
)

type statusListener struct {
	remote bool
	ready  chan struct{}
	queue  []object
}

func (q *statusListener) push(v object) {
	q.queue = append(q.queue, v)
	select {
	case q.ready <- struct{}{}:
	default:
	}
}

type statusEntry struct {
	remoteWriter  sync.Mutex
	mu            sync.Mutex
	cwd           string
	local, remote object
	totals        bool
	subs          map[*statusListener]bool
	wake          chan struct{}
	stop          context.CancelFunc
	// These fields are protected by the registry mutex.
	users int
	used  time.Time
}
type statusRegistry struct {
	statusPR map[statusPRKey]*list.Element
	prOrder  list.List
	queued   map[string]*statusRefresh
	mu       sync.Mutex
	entries  map[string]*statusEntry
}

func (reg *statusRegistry) acquire(cwd string) (*statusEntry, func()) {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if reg.entries == nil {
		reg.entries = map[string]*statusEntry{}
	}
	e := reg.entries[cwd]
	if e == nil {
		e = &statusEntry{cwd: cwd, subs: map[*statusListener]bool{}, wake: make(chan struct{}, 1)}
		reg.entries[cwd] = e
	}
	e.users++
	e.used = time.Now()
	return e, func() {
		reg.mu.Lock()
		defer reg.mu.Unlock()
		e.users--
		for len(reg.entries) > 256 {
			var victim *statusEntry
			for _, v := range reg.entries {
				if v.users == 0 && (victim == nil || v.used.Before(victim.used)) {
					victim = v
				}
			}
			if victim == nil {
				break
			}
			delete(reg.entries, victim.cwd)
		}
	}
}
func (e *statusEntry) wantsRemote() bool {
	for q := range e.subs {
		if q.remote {
			return true
		}
	}
	return false
}
func (e *statusEntry) publish(kind, key string, value object) {
	v := object{"_tag": kind, key: value}
	for q := range e.subs {
		q.push(v)
	}
}
func (e *statusEntry) setRemote(v object) {
	if reflect.DeepEqual(e.remote, v) {
		return
	}
	e.remote = v
	e.publish("remoteUpdated", "remote", v)
}
func (e *statusEntry) setLocal(v object, totals bool) {
	if e.local != nil && e.local["refName"] != v["refName"] {
		e.setRemote(nil)
	}
	e.totals = totals
	if reflect.DeepEqual(e.local, v) {
		return
	}
	e.local = v
	e.publish("localUpdated", "local", v)
}
func (e *statusEntry) refresh(ctx context.Context, s *Server, totals, remote, fetch, digest bool, policyCwd string) (object, error) {
	if remote {
		e.mu.Unlock()
		e.remoteWriter.Lock()
		defer e.remoteWriter.Unlock()
		e.mu.Lock()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	local, err := readGitLocal(ctx, e.cwd, totals)
	if err != nil {
		return nil, err
	}
	e.setLocal(local, totals)
	common := ""
	if local["isRepo"] == true && (digest || fetch) {
		common = gitRead(ctx, e.cwd, "rev-parse", "--path-format=absolute", "--git-common-dir")
	}
	if remote {
		if fetch && s.fetchInterval() > 0 {
			branch := rawString(local, "refName")
			e.mu.Unlock()
			s.fetchStatusUpstream(ctx, e.cwd, common, branch)
			e.mu.Lock()
			if gitRead(ctx, e.cwd, "for-each-ref", "--format=%(upstream:remotename)", "refs/heads/"+branch) != "" {
				local, err = readGitLocal(ctx, e.cwd, totals)
				if err != nil {
					return nil, err
				}
				e.setLocal(local, totals)
			}
		}
		r := readGitRemote(ctx, e.cwd, local)
		if fetch && r != nil && local["isDefaultRef"] == true && local["hasWorkingTreeChanges"] == false && r["hasUpstream"] == true && r["aheadCount"] == 0 && r["behindCount"].(int) > 0 && s.fetchInterval() > 0 && s.autoPullEnabled(policyCwd) {
			s.waitForStatusFetch(ctx, e.cwd, common)
			check, checkErr := readGitLocal(ctx, e.cwd, false)
			if checkErr == nil && check["refName"] == local["refName"] && check["isDefaultRef"] == true && check["hasWorkingTreeChanges"] == false {
				if _, err := pullGit(ctx, e.cwd); err == nil {
					digest = false
					s.branches.slot(common).invalidated.Store(true)
				}
			}
			local, err = readGitLocal(ctx, e.cwd, totals)
			if err != nil {
				return nil, err
			}
			e.setLocal(local, totals)
			r = readGitRemote(ctx, e.cwd, local)
		}
		e.mu.Unlock()
		e.applyForgeStatus(ctx, s, local, r, digest)
		e.mu.Lock()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if e.local != nil && local["refName"] == e.local["refName"] {
			e.setRemote(r)
		}

	}
	out := maps.Clone(local)
	r := e.remote
	if r == nil {
		r = emptyGitRemote()
	}
	maps.Copy(out, r)
	if digest {
		if hash := gitStatusDigest(ctx, e.cwd, common); hash != "" {
			out["refsDigest"] = hash
		}
	}
	return out, nil
}

type statusRefresh struct {
	done   chan struct{}
	result object
	err    error
}

func (s *Server) gitStatusCall(ctx context.Context, r gitInput, pull bool) (object, error) {
	if pull || r.localOnly {
		return s.readStatusCall(ctx, r, pull)
	}
	reg := &s.statuses
	reg.mu.Lock()
	if reg.queued == nil {
		reg.queued = map[string]*statusRefresh{}
	}
	pending, running := reg.queued[r.cwd]
	if pending == nil {
		pending = &statusRefresh{done: make(chan struct{})}
		if running {
			reg.queued[r.cwd] = pending
		} else {
			reg.queued[r.cwd] = nil
			s.jobs.Go(func() { s.runStatusRefreshes(r, pending) })
		}
	}
	reg.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-pending.done:
		return pending.result, pending.err
	}
}

// Requests received during one read share a follow-up that sees later repository changes.
func (s *Server) runStatusRefreshes(r gitInput, call *statusRefresh) {
	reg := &s.statuses
	for call != nil {
		call.result, call.err = s.readStatusCall(s.ctx, r, false)
		reg.mu.Lock()
		close(call.done)
		call = reg.queued[r.cwd]
		if call == nil {
			delete(reg.queued, r.cwd)
		} else {
			reg.queued[r.cwd] = nil
		}
		reg.mu.Unlock()
	}
}
func (s *Server) readStatusCall(ctx context.Context, r gitInput, pull bool) (object, error) {
	cwd := canonicalBranchPath(r.cwd)
	e, release := s.statuses.acquire(cwd)
	defer release()
	e.mu.Lock()
	defer e.mu.Unlock()
	if pull {
		common := gitRead(ctx, cwd, "rev-parse", "--path-format=absolute", "--git-common-dir")
		s.waitForStatusFetch(ctx, cwd, common)
		v, err := pullGit(ctx, r.cwd)
		if common != "" {
			s.branches.slot(common).invalidated.Store(true)
		}
		if err == nil {
			_, _ = e.refresh(ctx, s, e.wantsRemote(), true, false, false, r.cwd)
			s.refreshBranch(cwd)
		}
		return v, err
	}
	return e.refresh(ctx, s, true, !r.localOnly, !r.localOnly, true, r.cwd)
}
func (s *Server) changedStatus(cwd string) {
	e, release := s.statuses.acquire(canonicalBranchPath(cwd))
	defer release()
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.subs) == 0 {
		e.local = nil
		e.remote = nil
		return
	}
	select {
	case e.wake <- struct{}{}:
	default:
	}
}
func (e *statusEntry) watch(ctx context.Context, s *Server, w *fsnotify.Watcher, head string) {
	var events <-chan fsnotify.Event
	var errs <-chan error
	if w != nil {
		defer w.Close()
		events = w.Events
		errs = w.Errors
	}
	interval := func() time.Duration {
		v := s.fetchInterval()
		if v <= 0 {
			return 30 * time.Second
		}
		return v
	}
	timer := time.NewTimer(interval())
	defer timer.Stop()
	for {
		poll := false
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-events:
			if !ok {
				events = nil
				continue
			}
			if ev.Name != head && filepath.Base(ev.Name) != "index" && ev.Name != filepath.Dir(head) {
				continue
			}
		case _, ok := <-errs:
			if !ok {
				errs = nil
			}
			continue
		case <-timer.C:
			timer.Reset(interval())
			poll = true
		case <-e.wake:
		}
		e.mu.Lock()
		if ctx.Err() != nil {
			e.mu.Unlock()
			return
		}
		active := e.wantsRemote()
		if !poll || (active && s.fetchInterval() > 0) {
			_, _ = e.refresh(ctx, s, active, active || e.remote != nil, poll || active && e.remote == nil, false, e.cwd)
		}
		e.mu.Unlock()
	}
}
func (c *socket) streamStatus(ctx context.Context, f rpcFrame, acks <-chan struct{}) {
	if !c.allowed(f.ID, "orchestration:read") {
		return
	}
	e, release := c.statuses.acquire(canonicalBranchPath(f.git.cwd))
	defer release()
	q := &statusListener{remote: !f.git.localOnly, ready: make(chan struct{}, 1)}
	e.mu.Lock()
	first := len(e.subs) == 0
	if first {
		head := gitRead(ctx, e.cwd, "rev-parse", "--path-format=absolute", "--git-path", "HEAD")
		var w *fsnotify.Watcher
		if head != "" {
			if watch, err := fsnotify.NewWatcher(); err == nil {
				if watch.Add(filepath.Dir(head)) == nil {
					w = watch
				} else {
					watch.Close()
				}
			}
		}
		child, stop := context.WithCancel(c.Server.ctx)
		e.stop = stop
		c.jobs.Add(1)
		go func() {
			defer c.jobs.Done()
			e.watch(child, c.Server, w, head)
		}()
	}
	active := q.remote || e.wantsRemote()
	cached := e.local != nil
	if !cached || active && !e.totals || first && rawString(e.local, "refName") != reviewHead(ctx, e.cwd) {
		v, err := readGitLocal(ctx, e.cwd, active)
		if err != nil {
			if first {
				e.stop()
			}
			e.mu.Unlock()
			var rpc *rpcFailure
			if errors.As(err, &rpc) {
				c.fail(f.ID, rpc.failure())
			} else {
				c.fail(f.ID, object{"_tag": "Die", "defect": err.Error()})
			}
			return
		}
		oldLocal, oldRemote := e.local, e.remote
		e.setLocal(v, active)
		if cached && !reflect.DeepEqual(oldRemote, e.remote) {
			q.push(object{"_tag": "remoteUpdated", "remote": e.remote})
		}
		if cached && !reflect.DeepEqual(oldLocal, v) {
			q.push(object{"_tag": "localUpdated", "local": v})
		}
	}
	e.subs[q] = true
	snapshot := object{"_tag": "snapshot", "local": e.local, "remote": e.remote}
	if q.remote && e.remote == nil {
		select {
		case e.wake <- struct{}{}:
		default:
		}
	}
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		delete(e.subs, q)
		if len(e.subs) == 0 {
			e.stop()
		}
		e.mu.Unlock()
	}()
	values := []object{snapshot}
	for {
		if len(values) > 0 {
			if c.write(object{"_tag": "Chunk", "requestId": f.ID, "values": values}) != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-acks:
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-q.ready:
		}
		e.mu.Lock()
		values = q.queue
		q.queue = nil
		e.mu.Unlock()
	}
}
