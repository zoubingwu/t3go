package server

import (
	"context"
	"errors"

	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

type terminalManager struct {
	generation       uint64
	polling          bool
	done             chan struct{}
	mu               sync.Mutex
	workers          sync.WaitGroup
	stopped          bool
	dir, version, id string
	sessions         map[terminalKey]*terminalSession
	closed           map[terminalKey]bool
	listeners        map[*terminalListener]bool
}
type terminalDelta struct {
	sequence int
	data     string
}

type terminalSession struct {
	generation            string
	deltaBase, deltaBytes int
	deltas                []terminalDelta
	terminalKey
	terminalGrid
	cwd, label, child, status, updated, pending, problem string
	vars                                                 map[string]string
	worktree, exitCode, exitSignal                       any
	process                                              *terminalProcess
	history                                              terminalHistory
	seq, inputCount                                      int
	stopOnSettle                                         bool
	script                                               *scriptMonitor
	timer                                                *time.Timer
	paste                                                *terminalPaste
}

var numberedTerminal = regexp.MustCompile("(?i)^term(?:inal)?-([0-9]+)(?:-[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12})?$")

func newTerminalManager(dir, version string) *terminalManager {
	return &terminalManager{done: make(chan struct{}), dir: filepath.Join(dir, "logs", "terminals"), version: version, id: uuid.NewString(), sessions: map[terminalKey]*terminalSession{}, closed: map[terminalKey]bool{}, listeners: map[*terminalListener]bool{}}
}
func (t *terminalSession) summary() object {
	var pid any
	if t.process != nil {
		pid = t.process.pid
	}
	return object{"threadId": t.thread, "terminalId": t.id, "cwd": t.cwd, "worktreePath": t.worktree, "status": t.status, "pid": pid, "exitCode": t.exitCode, "exitSignal": t.exitSignal, "hasRunningSubprocess": t.child != "", "label": t.displayLabel(), "updatedAt": t.updated}
}
func (t *terminalSession) snapshot(limit int, supportsState bool) object {
	v := t.summary()
	delete(v, "hasRunningSubprocess")
	v["supportsConditionalWrites"] = true
	v["cols"] = t.cols
	v["rows"] = t.rows
	v["sequence"] = t.seq
	v["sessionGeneration"] = t.generation
	history := t.history.value()
	held := t.pending
	if len(held) > 4096 && !strings.HasPrefix(held, "\x1b[") {
		if supportsState {
			if state := terminalState(held); state != 0 {
				v["historySequenceState"] = state
			}
		} else {
			history += held[:2]
			if strings.HasSuffix(held, "\x1b") {
				history += "\x1b"
			}
		}
	} else {
		history += held
	}
	retained, state := retainTerminal(history, limit)
	v["history"] = retained
	if supportsState && state != termGround {
		v["historySequenceState"] = state
	}
	if t.problem != "" {
		v["error"] = t.problem
	}
	return v
}

// Fall back to a full snapshot across restarts, clears and incomplete escape sequences.
func (t *terminalSession) rememberOutput(data string) {
	const maxDeltaBytes = 256 << 10
	if t.pending != "" || len(data) > maxDeltaBytes {
		t.deltaBase, t.deltaBytes, t.deltas = t.seq, 0, nil
		return
	}
	for len(t.deltas) >= 512 || t.deltaBytes+len(data) > maxDeltaBytes {
		first := t.deltas[0]
		t.deltaBase = first.sequence
		t.deltaBytes -= len(first.data)
		t.deltas[0] = terminalDelta{}
		t.deltas = t.deltas[1:]
	}
	t.deltas = append(t.deltas, terminalDelta{t.seq, data})
	t.deltaBytes += len(data)
}

func (t *terminalSession) resumeSnapshot(p object, limit int) object {
	after, ok := p["afterSequence"].(float64)
	if !ok || !safeInteger(after) || int(after) < t.deltaBase || int(after) > t.seq || p["sessionGeneration"] != t.generation || t.pending != "" {
		return nil
	}
	var history strings.Builder
	for _, d := range t.deltas {
		if d.sequence > int(after) {
			if limit >= 0 && history.Len()+len(d.data) > limit {
				return nil
			}
			history.WriteString(d.data)
		}
	}
	v := t.snapshot(0, false)
	v["history"], v["incremental"] = history.String(), true
	delete(v, "historySequenceState")
	return v
}

func (m *terminalManager) event(t *terminalSession, kind string, fields object) {
	t.seq++
	switch kind {
	case "started", "cleared", "error":
		m.generation++
		t.generation = m.id + ":" + strconv.FormatUint(m.generation, 10)
		t.deltaBase, t.deltaBytes, t.deltas = t.seq, 0, nil
	case "output":
		t.rememberOutput(rawString(fields, "data"))
	}
	t.updated = now()
	if fields == nil {
		fields = object{}
	}
	fields["sequence"] = t.seq
	fields["threadId"] = t.thread
	fields["terminalId"] = t.id
	fields["type"] = kind
	if t.script != nil {
		t.script.event(kind, fields)
	}
	m.publish(t, kind, fields)
}
func (m *terminalManager) persist(t *terminalSession) error {
	if t.timer != nil {
		t.timer.Stop()
		t.timer = nil
	}
	if e := os.MkdirAll(m.dir, 0700); e != nil {
		return e
	}
	return atomicFile(filepath.Join(m.dir, t.names()[0]), []byte(t.history.value()))
}
func (m *terminalManager) output(t *terminalSession, p *terminalProcess, data string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped || t.process != p {
		return
	}
	if t.pending != "" {
		t.deltaBase = t.seq + 1
	}
	visible, pending := terminalVisible(t.pending, data)
	t.pending = pending
	t.history.add(visible)
	if t.timer == nil {
		t.timer = time.AfterFunc(250*time.Millisecond, func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			if !m.stopped && m.sessions[t.terminalKey] == t && t.process == p {
				_ = m.persist(t)
			}
		})
	}
	m.event(t, "output", object{"data": data})
}
func (m *terminalManager) run(t *terminalSession, p *terminalProcess) {
	defer m.workers.Done()
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		buf := make([]byte, 32<<10)
		tail := []byte{}
		for {
			n, e := p.Read(buf)
			if n > 0 {
				data := append(tail, buf[:n]...)
				end := len(data)
				for i := max(0, end-utf8.UTFMax+1); i < end; i++ {
					if utf8.RuneStart(data[i]) && !utf8.FullRune(data[i:]) {
						end = i
						break
					}
				}
				if end > 0 {
					m.output(t, p, strings.ToValidUTF8(string(data[:end]), "�"))
				}
				tail = append([]byte{}, data[end:]...)
			}
			if e != nil {
				if len(tail) > 0 {
					m.output(t, p, "�")
				}
				return
			}
		}
	}()
	code, sig := p.wait()
	select {
	case <-readDone:
	case <-time.After(250 * time.Millisecond):
	}
	p.Close()
	<-readDone
	m.mu.Lock()
	defer m.mu.Unlock()
	if t.process != p {
		return
	}
	t.process = nil
	t.child = ""
	t.status = "exited"
	t.exitCode = code
	t.exitSignal = sig
	t.pending = ""
	t.endPaste()
	_ = m.persist(t)
	m.event(t, "exited", object{"exitCode": code, "exitSignal": sig})
	m.evictInactive()
}
func (m *terminalManager) closeProcess(t *terminalSession) {
	if t.process != nil {
		p := t.process
		t.process = nil
		t.child = ""
		t.endPaste()
		p.kill()
	}
}
func (m *terminalManager) shutdown() {
	m.mu.Lock()
	m.stopped = true
	close(m.done)
	for _, t := range m.sessions {
		m.closeProcess(t)
		_ = m.persist(t)
	}
	m.mu.Unlock()
	m.workers.Wait()
}
func (m *terminalManager) resize(t *terminalSession, g terminalGrid) error {
	if t == nil || t.process == nil {
		return nil
	}
	if g.cols == 0 {
		g.cols = t.cols
	}
	if g.rows == 0 {
		g.rows = t.rows
	}
	if t.terminalGrid == g {
		return nil
	}
	if e := t.process.resize(g.cols, g.rows); e != nil {
		return &rpcFailure{object{"_tag": "TerminalResizeError", "threadId": t.thread, "terminalId": t.id, "terminalPid": t.process.pid, "cols": g.cols, "rows": g.rows, "cause": namedCause("Error", e.Error(), nil)}}
	}
	t.terminalGrid = g
	m.event(t, "activity", object{"hasRunningSubprocess": t.child != "", "label": t.displayLabel(), "cols": g.cols, "rows": g.rows})
	return nil
}
func (m *terminalManager) open(r terminalInput, p object) (*terminalSession, error) {
	if m.stopped {
		return nil, context.Canceled
	}
	i, e := os.Stat(r.cwd)
	if e != nil {
		tag := "TerminalCwdStatError"
		v := object{"cwd": r.cwd}
		if errors.Is(e, os.ErrNotExist) {
			tag = "TerminalCwdNotFoundError"
		} else {
			v["cause"] = fileCause(e, "stat", r.cwd)
		}
		v["_tag"] = tag
		return nil, &rpcFailure{v}
	}
	if !i.IsDir() {
		return nil, &rpcFailure{object{"_tag": "TerminalCwdNotDirectoryError", "cwd": r.cwd}}
	}
	t, existing := m.sessions[r.terminalKey]
	if !existing {
		h, e := m.loadHistory(r.terminalKey)
		if e != nil {
			return nil, &rpcFailure{object{"_tag": "TerminalHistoryError", "threadId": r.thread, "terminalId": r.id, "operation": "read", "cause": namedCause("Error", e.Error(), nil)}}
		}
		label := r.id
		if v := numberedTerminal.FindStringSubmatch(label); v != nil {
			label = "Terminal " + v[1]
		}
		t = &terminalSession{terminalKey: r.terminalKey, terminalGrid: terminalGrid{120, 30}, label: label, history: h}
		m.sessions[r.terminalKey] = t
		delete(m.closed, r.terminalKey)
	}
	if stop, ok := p["stopOnSettle"].(bool); ok {
		t.stopOnSettle = stop
	}
	if existing {
		work, ok := p["worktreePath"]
		if !ok {
			work = t.worktree
		}
		if t.process != nil && t.cwd == r.cwd && work == t.worktree && maps.Equal(t.vars, r.vars) {
			return t, m.resize(t, r.terminalGrid)
		}
		m.closeProcess(t)
		t.history = terminalHistory{}
		t.pending = ""
		_ = m.persist(t)
	}
	if r.cols > 0 {
		t.cols = r.cols
	}
	if r.rows > 0 {
		t.rows = r.rows
	}
	t.cwd = r.cwd
	t.vars = r.vars
	if work, ok := p["worktreePath"]; ok {
		t.worktree = work
	}
	t.exitCode = nil
	t.exitSignal = nil
	t.problem = ""
	proc, e := launchTerminal(r.cwd, r.thread, m.version, r.vars, t.terminalGrid)
	if e != nil {
		t.problem = e.Error()
		t.status = "error"
		m.event(t, "error", object{"message": e.Error()})
		m.evictInactive()
		return t, nil
	}
	t.process = proc
	t.status = "running"
	m.event(t, "started", nil)
	m.workers.Add(1)
	go m.run(t, proc)
	if !m.polling {
		m.polling = true
		m.workers.Add(1)
		go m.pollActivity()
	}
	return t, nil
}
func (m *terminalManager) closeTerm(k terminalKey, remove bool) {
	if t := m.sessions[k]; t != nil {
		m.closeProcess(t)
		_ = m.persist(t)
		delete(m.sessions, k)
		m.event(t, "closed", nil)
	}
	m.closed[k] = true
	if remove {
		for _, n := range k.names() {
			_ = os.Remove(filepath.Join(m.dir, n))
		}
	}
}
func (m *terminalManager) closeThread(thread string, remove bool) {
	for k := range m.sessions {
		if k.thread == thread {
			m.closeTerm(k, remove)
		}
	}
	if !remove {
		return
	}
	entries, _ := os.ReadDir(m.dir)
	prefix := "terminal_" + terminalEncoded(thread)
	hashed := "terminal_sha256." + terminalHash(thread)
	names := (terminalKey{thread, "term-1"}).names()
	for _, d := range entries {
		n := d.Name()
		if !d.IsDir() && (slices.Contains(names, n) || strings.HasPrefix(n, prefix+"_") || strings.HasPrefix(n, hashed+"_")) {
			_ = os.Remove(filepath.Join(m.dir, n))
		}
	}
}
func withTerminalWorkspace[T any](ctx context.Context, c *socket, r terminalInput, p object, launch func() (T, error)) (T, error) {
	if r.cwd == "" {
		return launch()
	}
	thread, _ := threadRow(c.exportReaders, r.thread)
	work := rawString(thread, "worktreePath")
	canRecover := thread["deletedAt"] == nil && work != "" && inDirectory(absDir(work), absDir(r.cwd))
	if canRecover {
		p["worktreePath"] = work
	}
	path := rawString(p, "worktreePath")
	if path == "" {
		path = r.cwd
	}
	release, err := c.worktreeLeases.acquire(ctx, reservationPath(path))
	if err != nil {
		var zero T
		return zero, err
	}
	defer release()
	result, err := launch()
	var failure *rpcFailure
	if !canRecover || !errors.As(err, &failure) || failure.value["_tag"] != "TerminalCwdNotFoundError" {
		return result, err
	}
	if _, cause := c.restoreThreadWorkspace(ctx, thread, work); cause != nil {
		return result, err
	}
	return launch()
}
func (c *socket) terminalCall(ctx context.Context, tag string, r terminalInput, p object) (any, error) {
	var e error
	m := c.terminals
	if tag == "terminal.write" {
		return nil, c.terminalWrite(r, p)
	}
	if tag == "terminal.open" {
		if e = c.terminalProviderEnvironment(&r, str(p, "providerInstanceId")); e != nil {
			return nil, e
		}
		return withTerminalWorkspace(ctx, c, r, p, func() (any, error) {
			m.mu.Lock()
			defer m.mu.Unlock()
			r.terminalGrid = m.sharedGrid(r.terminalKey, r.terminalGrid)
			t, err := m.open(r, p)
			if err != nil {
				return nil, err
			}
			return t.snapshot(-1, false), nil
		})
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	t := m.sessions[r.terminalKey]
	switch tag {
	case "terminal.resize":
		for l := range m.listeners {
			if l.viewer == c && l.key == r.terminalKey {
				l.grid = r.terminalGrid
			}
		}
		return nil, m.resize(t, m.sharedGrid(r.terminalKey, r.terminalGrid))
	case "terminal.clear":
		if t == nil {
			return nil, r.failure("TerminalSessionLookupError")
		}
		t.history = terminalHistory{}
		v := object{}
		if t.pending != "" {
			v["pendingControlSequence"] = t.pending
		}
		m.event(t, "cleared", v)
		return nil, m.persist(t)
	case "terminal.close":
		if r.id != "" {
			m.closeTerm(r.terminalKey, p["deleteHistory"] == true)
		} else {
			m.closeThread(r.thread, p["deleteHistory"] == true)
		}
	}
	return nil, nil
}

// Keep at most 128 stopped sessions, leaving their history available for a later open.
func (m *terminalManager) evictInactive() {
	if len(m.sessions) <= 128 {
		return
	}
	var inactive []*terminalSession
	for _, t := range m.sessions {
		if t.process == nil {
			inactive = append(inactive, t)
		}
	}
	if len(inactive) <= 128 {
		return
	}
	slices.SortFunc(inactive, func(a, b *terminalSession) int {
		if n := strings.Compare(a.updated, b.updated); n != 0 {
			return n
		}
		if n := strings.Compare(a.thread, b.thread); n != 0 {
			return n
		}
		return strings.Compare(a.id, b.id)
	})
	for _, t := range inactive[:len(inactive)-128] {
		delete(m.sessions, t.terminalKey)
		m.closed[t.terminalKey] = true
	}
}
