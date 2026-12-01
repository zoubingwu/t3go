package server

import (
	"strings"
	"time"
	"unicode/utf16"
)

const pasteStart = "\x1b[200~"
const pasteEnd = "\x1b[201~"

type terminalPaste struct {
	owner     *socket
	bracketed bool
	tail      string
	last      time.Time
	done      chan struct{}
}

func (t *terminalSession) endPaste() {
	if t.paste != nil {
		close(t.paste.done)
		t.paste = nil
	}
}
func (m *terminalManager) expirePaste(t *terminalSession, p *terminalProcess, a *terminalPaste) {
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-a.done:
			return
		case <-timer.C:
		}
		p.writeMu.Lock()
		m.mu.Lock()
		if t.paste != a || t.process != p {
			m.mu.Unlock()
			p.writeMu.Unlock()
			return
		}
		remaining := time.Until(a.last.Add(15 * time.Second))
		if remaining <= 0 {
			t.endPaste()
		}
		m.mu.Unlock()
		if remaining <= 0 {
			if a.bracketed {
				_, _ = p.Write([]byte(pasteEnd))
			}
			p.writeMu.Unlock()
			return
		}
		p.writeMu.Unlock()
		timer.Reset(remaining)
	}
}
func (c *socket) terminalWrite(r terminalInput, input object) error {
	m := c.terminals
	phase := rawString(input, "bracketedPaste")
	bracketed := phase != ""
	if !bracketed {
		phase = rawString(input, "plainWrite")
	}
	data := rawString(input, "data")
	binary := input["binary"] == true
	reply := input["reply"] == true
	m.mu.Lock()
	t := m.sessions[r.terminalKey]
	if r.waitingFor != nil && (t == nil || t.process != r.waitingFor) {
		m.mu.Unlock()
		return r.failure("TerminalNotRunningError")
	}
	if pid, ok := input["expectedPid"].(float64); ok && (t == nil || t.process == nil || float64(t.process.pid) != pid) {
		m.mu.Unlock()
		return &rpcFailure{object{"_tag": "TerminalProcessChangedError"}}
	}
	if t == nil {
		m.mu.Unlock()
		return r.failure("TerminalSessionLookupError")
	}
	proc := t.process
	if proc == nil {
		exited := t.status == "exited"
		m.mu.Unlock()
		if exited {
			return nil
		}
		return r.failure("TerminalNotRunningError")
	}
	if reply && !m.queryResponder(r.terminalKey, c) {
		m.mu.Unlock()
		return nil
	}
	m.mu.Unlock()
	fail := func(reason string) error {
		return &rpcFailure{object{"_tag": "TerminalWriteError", "threadId": r.thread, "terminalId": r.id, "terminalPid": proc.pid, "cause": reason}}
	}
	if phase != "" && (binary || reply || (bracketed && input["plainWrite"] != nil)) {
		return fail("Invalid split terminal write")
	}
	for {
		proc.writeMu.Lock()
		m.mu.Lock()
		if t.process != proc {
			m.mu.Unlock()
			proc.writeMu.Unlock()
			return r.failure("TerminalNotRunningError")
		}
		a := t.paste
		if a != nil && (phase == "" || phase == "start") {
			m.mu.Unlock()
			proc.writeMu.Unlock()
			if phase == "start" && a.owner == c {
				return fail("Split terminal write already active")
			}
			select {
			case <-a.done:
				continue
			case <-c.connectionCtx.Done():
				return c.connectionCtx.Err()
			}
		}
		var why string
		skip := false
		switch phase {
		case "start":
			if bracketed && !strings.HasPrefix(data, pasteStart) {
				why = "Missing start of bracketed paste"
				break
			}
			a = &terminalPaste{owner: c, bracketed: bracketed, done: make(chan struct{}), last: time.Now()}
			t.paste = a
			m.workers.Add(1)
			go func() { defer m.workers.Done(); m.expirePaste(t, proc, a) }()
		case "continue", "end", "abort":
			if a == nil || a.owner != c || a.bracketed != bracketed {
				if phase == "abort" {
					skip = true
				} else {
					why = "Split terminal write is no longer active"
				}
				break
			}
			if bracketed && phase == "end" && !strings.HasSuffix(a.tail+data, pasteEnd) {
				why = "Missing end of bracketed paste"
				break
			}
			if phase == "abort" {
				data = pasteEnd
				skip = !bracketed
			}
			a.last = time.Now()
			if phase != "continue" {
				t.endPaste()
			}
		}
		if a != nil && why == "" && (phase == "start" || phase == "continue") {
			tail := a.tail + data
			a.tail = tail[max(0, len(tail)-len(pasteEnd)+1):]
		}
		if !skip && why == "" {
			t.inputCount++
		}
		m.mu.Unlock()
		defer proc.writeMu.Unlock()
		if why != "" {
			return fail(why)
		}
		if skip {
			return nil
		}
		b := []byte(data)
		if binary {
			units := utf16.Encode([]rune(data))
			b = make([]byte, len(units))
			for i, u := range units {
				b[i] = byte(u)
			}
		}
		if _, e := proc.Write(b); e != nil {
			return fail(e.Error())
		}
		return nil
	}
}

// A pending write must not hold the WebSocket reader that receives the final paste chunk.
func (c *socket) pendingTerminalWrite(f *rpcFrame) bool {
	phase := rawString(f.Payload, "bracketedPaste")
	if phase == "" {
		phase = rawString(f.Payload, "plainWrite")
	}
	if phase != "" && phase != "start" {
		return false
	}
	m := c.terminals
	m.mu.Lock()
	defer m.mu.Unlock()
	t := m.sessions[f.terminal.terminalKey]
	if t == nil || t.paste == nil {
		return false
	}
	f.terminal.waitingFor = t.process
	return true
}
