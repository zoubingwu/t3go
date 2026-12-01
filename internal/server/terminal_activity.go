package server

import (
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

type terminalTask struct {
	pid, parent int
	name        string
}

func taskLabel(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 1 && (s[0] == '[' && s[len(s)-1] == ']' || s[0] == '(' && s[len(s)-1] == ')') {
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	if s == "" {
		return ""
	}
	s = filepath.Base(s)
	if runtime.GOOS == "windows" && strings.HasSuffix(strings.ToLower(s), ".exe") {
		s = s[:len(s)-4]
	}
	return utf16Prefix(s, 128)
}
func (m *terminalManager) pollActivity() {
	defer m.workers.Done()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-m.done:
			return
		case <-ticker.C:
		}
		m.mu.Lock()
		active := map[*terminalSession]*terminalProcess{}
		for _, t := range m.sessions {
			if t.process != nil {
				active[t] = t.process
			}
		}
		if len(active) == 0 || m.stopped {
			m.polling = false
			m.mu.Unlock()
			return
		}
		m.mu.Unlock()
		table, e := terminalTaskList()
		if e != nil {
			continue
		}
		lookup := terminalChildLookup(table)
		m.mu.Lock()
		for t, p := range active {
			if t.process != p || m.stopped {
				continue
			}
			child := lookup(p)
			if t.child != child {
				t.child = child
				m.event(t, "activity", object{"hasRunningSubprocess": child != "", "label": t.displayLabel()})
			}
		}
		m.mu.Unlock()
	}
}
func (t *terminalSession) displayLabel() string {
	if t.child != "" {
		return t.child
	}
	return t.label
}

func terminalChildLookup(table []terminalTask) func(*terminalProcess) string {
	children := map[int][]terminalTask{}
	names := map[int]string{}
	for _, task := range table {
		children[task.parent] = append(children[task.parent], task)
		names[task.pid] = taskLabel(task.name)
	}
	return func(p *terminalProcess) string {
		root := names[p.pid]
		child := ""
		if runtime.GOOS != "windows" && root != "" && root != taskLabel(p.shell) && !slices.Contains([]string{"bash", "zsh", "fish", "sh", "dash", "ksh", "mksh", "tcsh", "csh", "nu"}, strings.TrimPrefix(root, "-")) {
			child = root
		} else {
			for _, c := range children[p.pid] {
				label := names[c.pid]
				if label != "" && (label != root || len(children[c.pid]) > 0) {
					child = label
					break
				}
			}
		}
		return child
	}
}

// Query current descendants before closing idle shells. Output or input during
// the query invalidates that shell's snapshot and keeps it open.
func (m *terminalManager) closeOnSettle(thread string) {
	m.closeIdleShells(thread, "", true)
}

func (m *terminalManager) closeIdleShells(thread, id string, settle bool) {
	type mark struct {
		p        *terminalProcess
		activity int
	}
	marks := map[terminalKey]mark{}
	m.mu.Lock()
	for k, t := range m.sessions {
		if k.thread != thread || id != "" && k.id != id {
			continue
		}
		if settle && t.stopOnSettle {
			m.closeTerm(k, false)
			continue
		}
		if t.process != nil && t.status == "running" {
			marks[k] = mark{t.process, t.seq + t.inputCount}
		}
	}
	m.mu.Unlock()
	if len(marks) == 0 {
		return
	}
	table, err := terminalTaskList()
	if err != nil {
		return
	}
	child := terminalChildLookup(table)
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, old := range marks {
		t := m.sessions[k]
		if t != nil && t.process == old.p && t.seq+t.inputCount == old.activity && child(old.p) == "" {
			m.closeTerm(k, false)
		}
	}
}

func (m *terminalManager) hasActiveSubprocess(thread string) bool {
	m.mu.Lock()
	running := map[*terminalProcess]bool{}
	for k, t := range m.sessions {
		if k.thread == thread && t.status == "running" && t.process != nil && !t.stopOnSettle {
			running[t.process] = t.child != ""
		}
	}
	m.mu.Unlock()
	if len(running) == 0 {
		return false
	}
	table, err := terminalTaskList()
	lookup := terminalChildLookup(table)
	for p, cached := range running {
		if err == nil && lookup(p) != "" || err != nil && cached {
			return true
		}
	}
	return false
}
