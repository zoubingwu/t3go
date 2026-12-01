package server

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

type linkedThreadRefreshes struct {
	wake     chan struct{}
	mu       sync.Mutex
	revision int64
	changed  chan struct{}
}

func (r *linkedThreadRefreshes) publish() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.revision++
	close(r.changed)
	r.changed = make(chan struct{})
}

func (r *linkedThreadRefreshes) current() (int64, <-chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.revision, r.changed
}

type linkedThreadView struct {
	key      string
	activeAt int64
}

type linkedThreadEvent struct {
	Lineage                          *struct{ SideChat bool }
	Title, ProjectID, UpdatedAt      string
	DeletedAt, ArchivedAt, SettledAt *string
	SettledOverride                  string
	PullRequests                     []struct {
		Host, Repository, Source string
		Number                   float64
	}
	Issues []struct{ Tracker, Host, Scope, Key string }
}

func (t linkedThreadEvent) view() string {
	if t.DeletedAt != nil || t.Lineage.SideChat {
		return ""
	}
	keys := make([]string, 0, len(t.PullRequests)+len(t.Issues))
	for _, p := range t.PullRequests {
		if p.Source == "stack-dismissed" {
			continue
		}
		k := pullKey(p.Host, p.Repository, p.Number)
		keys = append(keys, k.host+"/"+k.repository+"#"+strconv.FormatFloat(k.number, 'f', -1, 64))
	}
	for _, issue := range t.Issues {
		keys = append(keys, issueKey(issue.Tracker, issue.Host, issue.Scope, issue.Key))
	}
	if len(keys) == 0 {
		return ""
	}
	slices.Sort(keys)
	return jsonValue([]any{keys, t.Title, t.ProjectID, t.ArchivedAt != nil, t.SettledAt != nil || t.SettledOverride == "settled"})
}

// Only the event reader owns the views. An absent entry is different from a
// thread already observed without links, especially after a server restart.
type linkedThreadObserver struct {
	views       map[string]linkedThreadView
	lastReorder time.Time
	reorder     *time.Timer
	cursor      int64
}

func (o *linkedThreadObserver) activity(id, at string) bool {
	v, known := o.views[id]
	if !known {
		return true
	}
	ms, ok := legacyTime(at)
	if v.key == "" || !ok || ms <= v.activeAt {
		return false
	}
	v.activeAt = ms
	o.views[id] = v
	return true
}

func (o *linkedThreadObserver) reorderAfterActivity(r *linkedThreadRefreshes) {
	if o.reorder != nil {
		return
	}
	remaining := time.Until(o.lastReorder.Add(10 * time.Second))
	if remaining > 0 {
		o.reorder = time.NewTimer(remaining)
		return
	}
	o.lastReorder = time.Now()
	r.publish()
}

func (o *linkedThreadObserver) observe(r *linkedThreadRefreshes, id, kind, at string, raw []byte) {
	if !strings.HasPrefix(kind, "thread.") {
		if o.activity(id, at) {
			o.reorderAfterActivity(r)
		}
		return
	}
	var t linkedThreadEvent
	if json.Unmarshal(raw, &t) != nil || t.Lineage == nil {
		return
	}
	key := t.view()
	previous, known := o.views[id]
	if kind == "thread.deleted" {
		delete(o.views, id)
	} else if !known || previous.key != key {
		stamp, _ := legacyTime(t.UpdatedAt)
		o.views[id] = linkedThreadView{key, stamp}
	}
	if (!known && kind != "thread.created") || key != previous.key {
		r.publish()
		return
	}
	if key != "" && o.activity(id, t.UpdatedAt) {
		o.reorderAfterActivity(r)
	}
}

func (s *Server) startLinkedThreadRefreshes() error {
	o := linkedThreadObserver{views: make(map[string]linkedThreadView)}
	if err := s.exportReaders.QueryRowContext(s.ctx, "SELECT coalesce(max(sequence),0) FROM orchestration_events").Scan(&o.cursor); err != nil {
		return err
	}
	r := &s.linkedRefreshes
	s.jobs.Go(func() {
		defer func() {
			if o.reorder != nil {
				o.reorder.Stop()
			}
		}()
		for {
			var due <-chan time.Time
			if o.reorder != nil {
				due = o.reorder.C
			}
			select {
			case <-s.ctx.Done():
				return
			case <-due:
				o.reorder = nil
				o.lastReorder = time.Now()
				r.publish()
			case <-r.wake:
				full, err := o.read(s)
				if err != nil && s.ctx.Err() == nil {
					// Retry a transient read even if this was the final notification.
					select {
					case <-s.ctx.Done():
						return
					case <-time.After(100 * time.Millisecond):
					}
				}
				if full || err != nil {
					r.notify()
				}
			}
		}
	})
	return nil
}

func (r *linkedThreadRefreshes) notify() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (o *linkedThreadObserver) read(s *Server) (bool, error) {
	const batch = 128
	rows, err := s.exportReaders.QueryContext(s.ctx, `SELECT sequence,stream_id,event_type,occurred_at,
	CASE WHEN event_type GLOB 'thread.*' THEN payload_json END
	FROM orchestration_events WHERE sequence>? AND application_event_version=2 AND aggregate_kind='thread'
	ORDER BY sequence LIMIT ?`, o.cursor, batch)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var seq int64
		var id, kind, at string
		var raw []byte
		if err := rows.Scan(&seq, &id, &kind, &at, &raw); err != nil {
			return false, err
		}
		o.observe(&s.linkedRefreshes, id, kind, at, raw)
		o.cursor = seq
		n++
	}
	return n == batch, rows.Err()
}

func (c *socket) streamLinkedThreadRefreshes(ctx context.Context, f rpcFrame, acks <-chan struct{}) {
	if !c.allowed(f.ID, "orchestration:read") {
		return
	}
	r := &c.linkedRefreshes
	revision, wake := r.current()
	next := max(1, revision)
	for ctx.Err() == nil {
		if next <= revision {
			values := make([]int64, revision-next+1)
			for i := range values {
				values[i] = next + int64(i)
			}
			select {
			case <-acks:
			default:
			}
			if c.write(object{"_tag": "Chunk", "requestId": f.ID, "values": values}) != nil {
				return
			}
			next = revision + 1
			select {
			case <-ctx.Done():
				return
			case <-acks:
			}
		} else {
			select {
			case <-ctx.Done():
				return
			case <-wake:
			}
		}
		revision, wake = r.current()
	}
}
