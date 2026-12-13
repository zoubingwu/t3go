package server

import (
	"context"
	"errors"
	"slices"
	"strings"
)

type terminalListener struct {
	supportsState          bool
	key                    terminalKey
	meta, answer, overflow bool
	viewer                 *socket
	grid                   terminalGrid
	limit                  int
	pending                []object
	bytes                  int
	wake                   chan struct{}
}

func (m *terminalManager) sharedGrid(key terminalKey, fallback terminalGrid) terminalGrid {
	var g terminalGrid
	for l := range m.listeners {
		if l.key != key || l.viewer == nil || l.grid.cols == 0 || l.grid.rows == 0 {
			continue
		}
		if g.cols == 0 {
			g = l.grid
		} else {
			g.cols = min(g.cols, l.grid.cols)
			g.rows = min(g.rows, l.grid.rows)
		}
	}
	if g.cols == 0 {
		return fallback
	}
	return g
}
func (m *terminalManager) queryResponder(key terminalKey, c *socket) bool {
	var own *terminalListener
	for l := range m.listeners {
		if l.key != key || l.viewer == nil {
			continue
		}
		if l.answer {
			return l.viewer == c
		}
		if l.viewer == c {
			own = l
		}
	}
	if own == nil {
		return false
	}
	own.answer = true
	return true
}
func (m *terminalManager) initial(l *terminalListener) object {
	if l.meta {
		rows := make([]object, 0, len(m.sessions))
		for _, t := range m.sessions {
			rows = append(rows, t.summary())
		}
		slices.SortFunc(rows, func(a, b object) int {
			if n := strings.Compare(rawString(b, "updatedAt"), rawString(a, "updatedAt")); n != 0 {
				return n
			}
			if v := strings.Compare(rawString(a, "threadId"), rawString(b, "threadId")); v != 0 {
				return v
			}
			return strings.Compare(rawString(a, "terminalId"), rawString(b, "terminalId"))
		})
		return object{"type": "snapshot", "terminals": rows, "managerId": m.id}
	}
	if t := m.sessions[l.key]; t != nil {
		return object{"type": "snapshot", "snapshot": t.snapshot(l.limit, l.supportsState)}
	}
	return object{"type": "closed", "threadId": l.key.thread, "terminalId": l.key.id}
}
func terminalEventSize(e object) int {
	n := 128
	for _, k := range []string{"threadId", "terminalId", "data", "message", "label", "pendingControlSequence"} {
		n += len(rawString(e, k))
	}
	if s, ok := e["snapshot"].(object); ok {
		for _, k := range []string{"threadId", "terminalId", "history", "cwd", "worktreePath", "label"} {
			n += len(rawString(s, k))
		}
	}
	return n
}
func (l *terminalListener) offer(v object) {
	if l.overflow {
		return
	}
	n := terminalEventSize(v)
	if len(l.pending) > 0 && l.bytes+n-terminalEventSize(l.pending[0]) > 8<<20 {
		l.overflow = true
		l.pending = nil
		l.bytes = 0
	} else {
		l.pending = append(l.pending, v)
		l.bytes += n
	}
	select {
	case l.wake <- struct{}{}:
	default:
	}
}
func (m *terminalManager) publish(t *terminalSession, kind string, v object) {
	for l := range m.listeners {
		if l.meta {
			switch kind {
			case "closed":
				l.offer(object{"type": "remove", "threadId": t.thread, "terminalId": t.id})
			case "output", "cleared":
			default:
				l.offer(object{"type": "upsert", "terminal": t.summary()})
			}
			continue
		}
		if l.key == t.terminalKey {
			if kind == "started" {
				l.offer(object{"type": "snapshot", "snapshot": t.snapshot(l.limit, l.supportsState)})
			} else {
				l.offer(v)
			}
		}
	}
}
func (c *socket) terminalSubscribe(f rpcFrame) (*terminalListener, error) {
	p := f.Payload
	r := f.terminal
	var e error
	m := c.terminals
	l := &terminalListener{supportsState: p["supportsSnapshotSequenceState"] == true, key: r.terminalKey, meta: f.Tag == "subscribeTerminalMetadata", limit: -1, wake: make(chan struct{}, 1)}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped {
		return nil, context.Canceled
	}
	t := m.sessions[r.terminalKey]
	if _, ok := p["maxHistoryBytes"].(float64); ok {
		l.limit, _ = terminalNumber(p, "maxHistoryBytes", false, 0, 0)
	}
	switch f.Tag {
	case "terminal.observe":
		if t == nil {
			return nil, r.failure("TerminalSessionLookupError")
		}
	case "terminal.attach":
		l.viewer = c
		l.grid = r.terminalGrid
		// Include this viewer when choosing the grid, before taking its first snapshot.
		m.listeners[l] = true
		r.terminalGrid = m.sharedGrid(l.key, r.terminalGrid)
		if t == nil && !(p["resume"] == true && m.closed[l.key]) || (t != nil && t.process == nil && r.cwd != "" && p["restartIfNotRunning"] == true && p["resume"] != true) {
			if r.cwd == "" {
				e = r.failure("TerminalSessionLookupError")
			} else if e = c.terminalProviderEnvironment(&r, str(p, "providerInstanceId")); e == nil {
				_, e = m.open(r, p)
			}
		} else if t != nil {
			e = m.resize(t, r.terminalGrid)
		}
		if e != nil {
			delete(m.listeners, l)
			return nil, e
		}
	}
	m.listeners[l] = true
	l.pending = nil
	l.bytes = 0
	if !l.meta && t != nil {
		if snapshot := t.resumeSnapshot(p, l.limit); snapshot != nil {
			l.offer(object{"type": "snapshot", "snapshot": snapshot})
			return l, nil
		}
	}
	l.offer(m.initial(l))
	return l, nil
}
func (c *socket) terminalStream(ctx context.Context, f rpcFrame, acks <-chan struct{}) {
	scope := "terminal:read"
	if f.Tag == "terminal.attach" {
		scope = "terminal:operate"
	}
	if !c.allowed(f.ID, scope) {
		return
	}
	subscribe := func() (*terminalListener, error) { return c.terminalSubscribe(f) }
	var l *terminalListener
	var e error
	if f.Tag == "terminal.attach" {
		l, e = withTerminalWorkspace(ctx, c, f.terminal, f.Payload, subscribe)
	} else {
		l, e = subscribe()
	}
	if e != nil {
		var typed *rpcFailure
		if errors.As(e, &typed) {
			c.fail(f.ID, typed.failure())
		} else {
			c.fail(f.ID, object{"_tag": "Die", "defect": e.Error()})
		}
		return
	}
	m := c.terminals
	defer func() {
		m.mu.Lock()
		delete(m.listeners, l)
		if l.viewer != nil {
			g := m.sharedGrid(l.key, terminalGrid{})
			if g.cols != 0 {
				_ = m.resize(m.sessions[l.key], g)
			}
		}
		m.mu.Unlock()
	}()
	var sizes []int
	inflight := 0
	for {
		for len(sizes) > 0 {
			select {
			case <-acks:
				inflight -= sizes[0]
				sizes = sizes[1:]
				continue
			default:
			}
			break
		}
		if !l.meta && (len(sizes) >= 8 || inflight >= 64<<10) || l.meta && len(sizes) >= 1 {
			select {
			case <-ctx.Done():
				return
			case <-acks:
				inflight -= sizes[0]
				sizes = sizes[1:]
				continue
			}
		}
		m.mu.Lock()
		if l.overflow {
			l.overflow = false
			l.offer(m.initial(l))
		}
		var values []object
		n := 128
		for len(l.pending) > 0 {
			v := l.pending[0]
			sz := terminalEventSize(v)
			if len(values) > 0 && n+sz > 64<<10 {
				break
			}
			values = append(values, v)
			n += sz
			l.bytes -= sz
			l.pending[0] = nil
			l.pending = l.pending[1:]
		}
		m.mu.Unlock()
		if len(values) == 0 {
			select {
			case <-ctx.Done():
				return
			case <-l.wake:
				continue
			}
		}
		if c.write(object{"_tag": "Chunk", "requestId": f.ID, "values": values}) != nil {
			return
		}
		sizes = append(sizes, n)
		inflight += n
	}
}
