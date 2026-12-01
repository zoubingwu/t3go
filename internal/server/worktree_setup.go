package server

import (
	"context"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

type setupRegistry struct {
	sync.Mutex
	byThread map[string]*worktreeSetup
	changed  chan struct{}
}

func (r *setupRegistry) notifyLocked() {
	if r.changed != nil {
		close(r.changed)
	}
	r.changed = make(chan struct{})
}

// The newest snapshot is sufficient for a reconnecting or slow subscriber.
type worktreeSetup struct {
	progressMu   sync.Mutex
	lastProgress time.Time
	server       *Server
	thread       string
	view         object
	stages       map[string]object
	cancel       context.CancelFunc
	done         chan struct{}
}

func (w launchWorkspace) beginSetup(ctx context.Context) (context.Context, *worktreeSetup) {
	if w.strategy["type"] != "worktree" && w.reuseBase == "" {
		return ctx, nil
	}
	ctx, cancel := context.WithCancel(ctx)
	t := &worktreeSetup{server: w.s, thread: w.thread, cancel: cancel, done: make(chan struct{}), stages: map[string]object{}}
	stages := []object{}
	ids := []string{"fetch", "checkout", "submodules", "setup-script", "agent"}
	base := rawString(w.strategy, "baseRef")
	if w.reuseBase != "" {
		ids, base = ids[3:], w.reuseBase
	}
	for _, id := range ids {
		stage := object{"id": id, "status": "pending", "startedAt": nil, "endedAt": nil, "detail": nil, "percent": nil, "tail": []string{}}
		t.stages[id] = stage
		stages = append(stages, stage)
	}
	r := &w.s.setups
	r.Lock()
	if r.byThread == nil {
		r.byThread = map[string]*worktreeSetup{}
	}
	seq := 0
	if prev := r.byThread[w.thread]; prev != nil {
		seq = prev.view["sequence"].(int) + 1
	}
	t.view = object{"threadId": w.thread, "phase": "running", "startedAt": now(), "endedAt": nil, "branch": w.strategy["branch"], "baseRef": base, "worktreePath": nil, "setupScript": nil, "error": nil, "sequence": seq, "stages": stages}
	r.byThread[w.thread] = t
	r.notifyLocked()
	r.Unlock()
	return ctx, t
}

func (t *worktreeSetup) update(change func()) {
	if t == nil {
		return
	}
	r := &t.server.setups
	r.Lock()
	if r.byThread[t.thread] != t || t.view["phase"] != "running" {
		r.Unlock()
		return
	}
	change()
	t.view["sequence"] = t.view["sequence"].(int) + 1
	r.notifyLocked()
	r.Unlock()
}

func (t *worktreeSetup) stage(id, status string, detail any) {
	t.update(func() {
		st := t.stages[id]
		at := now()
		if st["startedAt"] == nil {
			st["startedAt"] = at
		}
		if status != "running" && st["endedAt"] == nil {
			st["endedAt"] = at
		}
		st["status"] = status
		if detail != nil {
			st["detail"] = detail
		}
	})
}
func (t *worktreeSetup) checkout(path string, branch any) {
	t.update(func() {
		t.view["worktreePath"], t.view["branch"] = path, branch
		if st := t.stages["submodules"]; st["status"] == "pending" {
			st["status"], st["detail"] = "skipped", "none"
		}
	})
	t.stage("checkout", "done", nil)
}

func (t *worktreeSetup) releaseAgent(ctx context.Context) error {
	if t == nil {
		return ctx.Err()
	}
	t.server.setups.Lock()
	defer t.server.setups.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	t.cancel = nil
	return nil
}

func (t *worktreeSetup) finish(phase string, failure any) {
	if t == nil {
		return
	}
	t.update(func() {
		t.cancel = nil
		at := now()
		t.view["endedAt"], t.view["phase"], t.view["error"] = at, phase, failure
		for _, st := range t.stages {
			if st["status"] == "running" {
				status := phase
				if phase == "cancelled" {
					status = "skipped"
				}
				st["status"], st["endedAt"] = status, at
			}
		}
	})
	s := t.server
	s.jobs.Go(func() {
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}
		r := &s.setups
		r.Lock()
		if r.byThread[t.thread] != t {
			r.Unlock()
			return
		}
		delete(r.byThread, t.thread)
		r.notifyLocked()
		r.Unlock()
	})
}

func (s *Server) cancelSetup(ctx context.Context, thread string) (object, error) {
	r := &s.setups
	r.Lock()
	t := r.byThread[thread]
	accepted := t != nil && t.cancel != nil && t.view["phase"] == "running"
	if accepted {
		t.cancel()
	}
	r.Unlock()
	if accepted {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-t.done:
		}
	}
	return object{"cancelled": accepted}, nil
}

func (c *socket) streamWorktreeSetup(ctx context.Context, f rpcFrame, acks <-chan struct{}) {
	if !c.allowed(f.ID, "orchestration:read") {
		return
	}
	id := rawString(f.Payload, "threadId")
	r := &c.setups
	var previous *worktreeSetup
	lastSeq := -2
	var window chunkWindow
	for {
		r.Lock()
		if r.changed == nil {
			r.changed = make(chan struct{})
		}
		changed := r.changed
		t := r.byThread[id]
		seq := -1
		var snapshot json.RawMessage
		if t != nil {
			seq = t.view["sequence"].(int)
			if previous != t || lastSeq != seq {
				snapshot, _ = json.Marshal(t.view)
			}
		}
		r.Unlock()
		if previous != t || lastSeq != seq {
			if !window.acquire(ctx, acks) || c.write(object{"_tag": "Chunk", "requestId": f.ID, "values": []json.RawMessage{snapshot}}) != nil {
				return
			}
			previous, lastSeq = t, seq
		}
		select {
		case <-ctx.Done():
			return
		case <-changed:
		}
	}
}

func (t *worktreeSetup) appendLine(line string) {
	t.update(func() {
		stage := t.stages["setup-script"]
		tail := stage["tail"].([]string)
		stage["tail"] = append(tail[max(0, len(tail)-3):], clampProgressText(line, 400))
	})
}

var checkoutPercent = regexp.MustCompile(`Updating files:\s+([0-9]+)%\s+\([0-9]+/[0-9]+\)`)
var submoduleCheckout = regexp.MustCompile(`^Submodule path '(.+)': `)

func (t *worktreeSetup) checkoutProgress(line string) {
	if m := checkoutPercent.FindStringSubmatch(line); m != nil {
		n, _ := strconv.Atoi(m[1])
		t.update(func() { t.stages["checkout"]["percent"] = min(n, 100) })
	}
}
func (t *worktreeSetup) checkoutDetail(detail string) {
	t.update(func() { t.stages["checkout"]["detail"] = clampProgressText(detail, 200) })
}

func (t *worktreeSetup) submoduleProgress(line string) {
	if m := submoduleCheckout.FindStringSubmatch(line); m != nil {
		t.update(func() { t.stages["submodules"]["detail"] = clampProgressText(m[1], 200) })
		return
	}
	if _, ok := parseCloneProgress(line); !ok {
		return
	}
	t.progressMu.Lock()
	defer t.progressMu.Unlock()
	if time.Since(t.lastProgress) < time.Second {
		return
	}
	t.lastProgress = time.Now()
	t.update(func() {
		t.stages["submodules"]["detail"] = clampProgressText(strings.Join(strings.Fields(line), " "), 200)
	})
}
