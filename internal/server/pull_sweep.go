package server

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"sync"
	"time"
)

const slowPullSync = 15 * time.Minute

type pullSyncClock struct {
	last, retryAt                  time.Time
	backoff                        time.Duration
	requested, missing, retryStack bool
}

func pullAge(snapshot object, field string, now time.Time, threshold time.Duration) bool {
	ms, ok := legacyTime(rawString(snapshot, field))
	return ok && now.Sub(time.UnixMilli(ms)) >= threshold
}

func (c *pullSyncClock) due(entries []pullSyncEntry, now time.Time) bool {
	if c.retryAt.After(now) {
		return false
	}
	if c.requested {
		return true
	}
	interval := slowPullSync
	active, nonfinal := false, false
	for _, entry := range entries {
		if entry.settled {
			continue
		}
		active = true
		pr := asObject(entry.link["snapshot"])
		if c.missing {
			continue
		}
		if entry.link["watch"] != nil || c.retryStack || pr == nil {
			return true
		}
		switch pr["state"] {
		case "merged":
			nonfinal = nonfinal || pr["mergedAt"] == nil
		case "closed":
			nonfinal = nonfinal || !pullAge(pr, "closedAt", now, 24*time.Hour)
		case "open":
			if !pullAge(pr, "updatedAt", now, 30*time.Minute) {
				return true
			}
			interval = 5 * time.Minute
			nonfinal = true
		}
	}
	return active && (c.missing || nonfinal) && now.Sub(c.last) >= interval
}

type pullHostGroup struct{ project, host string }
type pullPoller struct {
	server *Server
	mu     sync.Mutex
	clocks map[pullSyncGroup]*pullSyncClock
	paused map[pullHostGroup]time.Time
}

func (s *Server) syncReportedPulls() {
	p := pullPoller{server: s, clocks: map[pullSyncGroup]*pullSyncClock{}, paused: map[pullHostGroup]time.Time{}}
	p.sweep(true)
	timer := time.NewTimer(time.Minute)
	defer timer.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-timer.C:
			p.sweep(true)
			timer.Reset(time.Minute)
		case <-s.pullReports.wake:
			p.sweep(false)
		}
	}
}

type pullSyncRepository struct{ project, host, repository string }

type pullSyncSweep struct {
	*pullPoller
	now     time.Time
	groups  map[pullSyncGroup][]pullSyncEntry
	fetched map[pullSyncGroup]object
	readers map[pullSyncRepository]func() (githubDiscussionRequest, error)
	persist sync.Mutex
	linked  map[string]map[threadPullKey]bool
}

func (p *pullPoller) sweep(full bool) {
	s := p.server
	groups, order, err := s.linkedPullGroups()
	if err != nil {
		if s.ctx.Err() == nil {
			fmt.Fprintln(os.Stderr, "read linked pull requests:", err)
		}
		return
	}
	w := pullSyncSweep{
		pullPoller: p, now: time.Now(), groups: groups,
		readers: make(map[pullSyncRepository]func() (githubDiscussionRequest, error)),
		fetched: make(map[pullSyncGroup]object), linked: make(map[string]map[threadPullKey]bool),
	}
	q := &s.pullReports
	q.mu.Lock()
	keys := q.pending
	q.pending = nil
	for g := range p.clocks {
		if groups[g] == nil {
			delete(p.clocks, g)
			delete(q.missing, g)
		}
	}
	q.mu.Unlock()
	hosts := map[pullHostGroup][]pullSyncGroup{}
	for _, g := range order {
		c := p.clocks[g]
		if c == nil {
			c = &pullSyncClock{}
			p.clocks[g] = c
		}
		if keys[g.key] {
			c.requested = true
			c.retryAt = time.Time{}
		}
		if full || c.requested {
			h := pullHostGroup{g.project, g.key.host}
			hosts[h] = append(hosts[h], g)
		}
	}
	for host, until := range p.paused {
		if !until.After(w.now) {
			delete(p.paused, host)
		}
	}
	var workers sync.WaitGroup
	slots := make(chan struct{}, 100)
	for host, work := range hosts {
		workers.Go(func() {
			var reads sync.WaitGroup
			defer reads.Wait()
			for _, g := range work {
				select {
				case slots <- struct{}{}:
				case <-s.ctx.Done():
					return
				}
				reads.Go(func() { defer func() { <-slots }(); w.readIfDue(host, g) })
			}
		})
	}
	workers.Wait()
}

func (w *pullSyncSweep) readIfDue(host pullHostGroup, g pullSyncGroup) {
	w.mu.Lock()
	c := w.clocks[g]
	due := !w.paused[host].After(time.Now()) && c.due(w.groups[g], w.now)
	requested, retry := c.requested, c.retryStack
	w.mu.Unlock()
	if !due {
		return
	}
	err := w.read(g, requested, retry)
	if err == nil || w.server.ctx.Err() != nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	var failure *rpcFailure
	if errors.As(err, &failure) && isActionReadLimited(failure) {
		q := &w.server.github.quota
		q.mu.Lock()
		cd := q.cooldowns[g.key.host+"\x00"]
		q.mu.Unlock()
		if cd.retryAt > 0 {
			until := time.UnixMilli(int64(cd.retryAt))
			if until.After(w.paused[host]) {
				w.paused[host] = until
			}
			return
		}
	}
	if c.backoff == 0 {
		c.backoff = time.Minute
	} else {
		c.backoff = min(slowPullSync, 2*c.backoff)
	}
	c.retryAt = w.now.Add(c.backoff)
}

func (w *pullSyncSweep) markMissing(g pullSyncGroup, err error) {
	var f *rpcFailure
	missing := errors.As(err, &f) && (f.value["reason"] == "not-found" || f.value["_tag"] == "PullRequestUnavailableError")
	if err != nil && !missing {
		return
	}
	w.mu.Lock()
	c := w.clocks[g]
	c.missing = missing
	if missing {
		c.requested = false
		c.last = w.now
	}
	w.mu.Unlock()
	q := &w.server.pullReports
	q.mu.Lock()
	if missing {
		if q.missing == nil {
			q.missing = map[pullSyncGroup]bool{}
		}
		q.missing[g] = true
	} else {
		delete(q.missing, g)
	}
	q.mu.Unlock()
}

func knownPullMergeability(prev, next object) object {
	if next["state"] == "open" && next["mergeability"] == "unknown" && prev["state"] == "open" && prev["updatedAt"] == next["updatedAt"] && prev["mergeability"] != nil {
		next = maps.Clone(next)
		next["mergeability"] = prev["mergeability"]
	}
	return next
}

// All numbers in a project and repository resolve against the same checkout during a sweep.
func (w *pullSyncSweep) reader(g pullSyncGroup, ref object) (githubDiscussionRequest, error) {
	key := pullSyncRepository{g.project, g.key.host, g.key.repository}
	w.mu.Lock()
	resolve := w.readers[key]
	if resolve == nil {
		resolve = sync.OnceValues(func() (githubDiscussionRequest, error) {
			return w.server.pullRequestReader(w.server.ctx, "summary", ref)
		})
		w.readers[key] = resolve
	}
	w.mu.Unlock()
	return resolve()
}

func (w *pullSyncSweep) read(g pullSyncGroup, requested, retry bool) error {
	s, entries := w.server, w.groups[g]
	ref := object{"host": g.key.host, "repository": entries[0].link["repository"], "number": g.key.number, "projectId": g.project}
	r, err := w.reader(g, ref)
	if err != nil {
		w.markMissing(g, err)
		return err
	}
	invalidate := func() {
		s.invalidatePullScope(pullRefScope(r.route, g.key.number))
		s.github.comments.refreshes.advance(1, false)
	}
	invalidated := requested || retry || slices.ContainsFunc(entries, func(e pullSyncEntry) bool {
		p := asObject(e.link["snapshot"])
		return p["state"] == "merged" && p["mergedAt"] == nil
	})
	if invalidated {
		invalidate()
	}
	if err := w.observeWatchedPulls(r, g, entries); err != nil && s.ctx.Err() == nil {
		fmt.Fprintln(os.Stderr, "observe watched pull request:", err)
	}
	pr, err := r.summary(s.ctx, ref, false)
	w.markMissing(g, err)
	if err != nil {
		return err
	}
	fields := maps.Clone(pr)
	for _, k := range []string{"provider", "projectId", "repository", "number", "url", "observedAt", "stack"} {
		delete(fields, k)
	}
	membership, known := pr["stack"]
	unstacked := known && membership == nil
	needsStack := requested || retry
	for _, e := range entries {
		prev := asObject(e.link["snapshot"])
		stack := asObject(e.link["stack"])
		unstacked = unstacked && stack == nil
		needsStack = needsStack || !samePullSnapshot(prev, knownPullMergeability(prev, fields)) || (known && stack["number"] != asObject(membership)["number"])
	}
	w.mu.Lock()
	c := w.clocks[g]
	flagged := c.retryStack
	needsStack = needsStack || flagged
	if needsStack {
		c.retryStack = false
	}
	w.mu.Unlock()
	var stack object
	if needsStack && !unstacked {
		if !invalidated && flagged {
			invalidate()
		}
		stack, err = r.cachedStack(s.ctx, ref, false)
		if err != nil {
			w.mu.Lock()
			c.retryStack = true
			w.mu.Unlock()
			var f *rpcFailure
			if errors.As(err, &f) && isActionReadLimited(f) {
				return err
			}
			return nil
		}
		if stack != nil {
			stack = pullStackIdentity(stack)
			stack["kind"] = "native"
		}
	}
	w.mu.Lock()
	if needsStack {
		w.fetched[g] = stack
		w.flagSiblings(g, stack)
	}
	c.last, c.requested, c.retryAt, c.backoff = w.now, false, time.Time{}, 0
	w.mu.Unlock()
	w.persist.Lock()
	defer w.persist.Unlock()
	for _, entry := range entries {
		next := stack
		if !needsStack {
			next = asObject(entry.link["stack"])
		}
		if w.linked[entry.thread] == nil {
			w.linked[entry.thread] = make(map[threadPullKey]bool)
		}
		if err := s.applyReportedPull(entry, g.key, fields, next, iso(w.now), w.linked[entry.thread]); err != nil && s.ctx.Err() == nil {
			w.mu.Lock()
			c.retryStack = true
			w.mu.Unlock()
			fmt.Fprintln(os.Stderr, "update linked pull request:", err)
		}
	}
	return nil
}

// Called with the sweep lock held. A concurrently read sibling may already have newer layers.
func (w *pullSyncSweep) flagSiblings(g pullSyncGroup, stack object) {
	if stack == nil {
		return
	}
	layers := arrayField(stack, "layers")
	for sibling, entries := range w.groups {
		if sibling == g || sibling.project != g.project || sibling.key.host != g.key.host || sibling.key.repository != g.key.repository {
			continue
		}
		fetched, read := w.fetched[sibling]
		for _, e := range entries {
			prev := fetched
			if !read {
				prev = asObject(e.link["stack"])
			}
			if prev != nil && prev["id"] == stack["id"] && !slices.EqualFunc(arrayField(prev, "layers"), layers, func(a, b any) bool { return asObject(a)["number"] == asObject(b)["number"] }) {
				w.clocks[sibling].retryStack = true
				break
			}
		}
	}
}
