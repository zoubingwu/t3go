package server

import (
	"context"
	"sync"
)

type pullRefreshFeed struct {
	mu               sync.Mutex
	epoch, published int64
	subscribers      map[*pullRefreshSubscriber]bool
}
type pullRefreshSubscriber struct {
	wake   chan struct{}
	values []int64
}

func (s *Server) refreshPullProject(project string) {
	s.invalidatePullScope("project:" + project)
	s.github.comments.refreshes.advance(1, true)
}

func (s *Server) invalidatePulls(ctx context.Context, p object) {
	filesOnly := p["filesViewedOnly"] == true
	var steps int64
	if ref := asObject(p["reference"]); ref != nil {
		if route, err := s.resolvePullRoute(ctx, ref, false); err == nil {
			steps++
			scope := pullRefScope(route, ref["number"])
			if filesOnly {
				s.pullRevisions.invalidateViewed(scope)
			} else {
				s.invalidatePullScope(scope)
			}
		}
	} else if !filesOnly {
		s.pullRevisions.listing.Add(1)
		viewers := &s.pullRevisions.lists.viewerFlights
		viewers.mu.Lock()
		s.pullRevisions.lists.viewers = nil
		viewers.entries = pullCacheWindow[string, *pullMemoryResult[string]]{}
		viewers.mu.Unlock()
		// Listings and file revisions each acquire a new epoch.
		steps = 2
	} else {
		s.pullRevisions.invalidateViewed("")
	}
	if ctx.Err() != nil {
		return
	}
	if !filesOnly {
		steps++
	}
	s.github.comments.refreshes.advance(steps, !filesOnly)
}

func (s *Server) afterPullMutation() {
	s.pullRevisions.listing.Add(1)
	s.github.comments.refreshes.advance(2, true)
}

func (f *pullRefreshFeed) currentEpoch() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.epoch
}

func (f *pullRefreshFeed) advance(steps int64, notify bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.epoch += steps
	if !notify {
		return
	}
	f.published = f.epoch
	for sub := range f.subscribers {
		sub.values = append(sub.values, f.epoch)
		select {
		case sub.wake <- struct{}{}:
		default:
		}
	}
}

func (c *socket) streamPullRefreshes(ctx context.Context, frame rpcFrame, acks <-chan struct{}) {
	if !c.allowed(frame.ID, "orchestration:read") {
		return
	}
	f := &c.github.comments.refreshes
	sub := &pullRefreshSubscriber{wake: make(chan struct{}, 1)}
	f.mu.Lock()
	if f.subscribers == nil {
		f.subscribers = map[*pullRefreshSubscriber]bool{}
	}
	f.subscribers[sub] = true
	if f.published > 0 {
		sub.values = []int64{f.published}
		sub.wake <- struct{}{}
	}
	f.mu.Unlock()
	defer func() { f.mu.Lock(); delete(f.subscribers, sub); f.mu.Unlock() }()
	for {
		select {
		case <-ctx.Done():
			return
		case <-sub.wake:
		}
		f.mu.Lock()
		values := sub.values
		sub.values = nil
		f.mu.Unlock()
		if len(values) == 0 {
			continue
		}
		select {
		case <-acks:
		default:
		}
		if c.write(object{"_tag": "Chunk", "requestId": frame.ID, "values": values}) != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-acks:
		}
	}
}
