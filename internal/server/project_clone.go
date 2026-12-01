package server

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

// Actions serialize directory ownership; the status lock also serves readers during slow Git operations.
type projectClones struct {
	actions  chan struct{}
	mu       sync.Mutex
	entries  []*projectClone
	sequence int64
	changed  chan struct{}
}

type projectClone struct {
	input     preparedClone
	state     object
	cancel    context.CancelFunc
	done      chan struct{}
	retention *time.Timer
}

func (r *projectClones) action(ctx context.Context) (func(), error) {
	select {
	case r.actions <- struct{}{}:
		return func() { <-r.actions }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (r *projectClones) find(id string) *projectClone {
	for _, c := range r.entries {
		if c.state["projectId"] == id {
			return c
		}
	}
	return nil
}

func (r *projectClones) publish() {
	if r.changed != nil {
		close(r.changed)
	}
	r.changed = make(chan struct{})
}

func (r *projectClones) advance(c *projectClone) {
	r.sequence++
	c.state["sequence"] = r.sequence
	r.publish()
}

func (r *projectClones) remove(c *projectClone) {
	if c.retention != nil {
		c.retention.Stop()
	}
	r.entries = slices.DeleteFunc(r.entries, func(v *projectClone) bool { return v == c })
}

func (r *projectClones) list() ([]object, <-chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.changed == nil {
		r.changed = make(chan struct{})
	}
	out := make([]object, len(r.entries))
	for i, c := range r.entries {
		out[i] = maps.Clone(c.state)
	}
	return out, r.changed
}

func (s *Server) startProjectClone(ctx context.Context, m object) (object, error) {
	r := &s.clones
	release, err := r.action(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	p, err := s.prepareClone(ctx, m)
	if err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	id, title := str(m, "projectId"), str(m, "title")
	busy := cloneFailure(p.provider, "A clone into this destination is already in progress.", nil)
	c := &projectClone{input: p, state: object{
		"projectId": id, "remoteUrl": redactCloneURL(p.remote), "destinationPath": p.dest, "repository": p.repo,
		"phase": "running", "stage": "connecting", "percent": nil, "detail": nil, "stalled": false,
		"error": nil, "startedAt": now(), "endedAt": nil,
	}}
	r.mu.Lock()
	r.sequence++
	c.state["sequence"] = r.sequence
	for _, v := range r.entries {
		if (v.state["projectId"] == id || v.input.dest == p.dest) && v.state["phase"] == "running" {
			r.mu.Unlock()
			return nil, busy
		}
	}
	r.entries = slices.DeleteFunc(r.entries, func(v *projectClone) bool {
		stale := v.state["projectId"] == id || v.input.dest == p.dest
		if stale && v.retention != nil {
			v.retention.Stop()
		}
		return stale
	})
	r.entries = append(r.entries, c)
	r.mu.Unlock()

	_, err = s.mutate(object{"type": "project.create", "commandId": "project-clone-create:" + id, "projectId": id, "workspaceRoot": p.dest, "title": title, "createWorkspaceRootIfMissing": true})
	if err != nil {
		cause := projectErrorCause(err)
		owner := ""
		if cause["name"] == "ProjectConflictError" {
			owner, _ = s.projectOwnerAt(p.dest)
		}
		r.mu.Lock()
		if owner == "" || r.find(owner) != nil {
			r.remove(c)
			r.publish()
			r.mu.Unlock()
			if owner != "" {
				return nil, busy
			}
			return nil, projectDispatchFailure("Failed to create clone project.", cause)
		}
		id = owner
		c.state["projectId"] = id
		r.mu.Unlock()
	}
	r.mu.Lock()
	r.publish()
	r.mu.Unlock()
	s.launchProjectClone(c, id)
	return object{"projectId": id, "cwd": p.dest, "remoteUrl": redactCloneURL(p.remote), "repository": p.repo}, nil
}

func (s *Server) launchProjectClone(c *projectClone, id string) {
	r := &s.clones
	ctx, cancel := context.WithCancel(s.ctx)
	done := make(chan struct{})
	r.mu.Lock()
	c.cancel, c.done = cancel, done
	r.mu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		cancel()
		close(done)
		return
	}
	s.jobs.Go(func() {
		defer close(done)
		defer cancel()
		s.runProjectClone(ctx, c, id)
	})
}

func (s *Server) runProjectClone(ctx context.Context, c *projectClone, id string) {
	r := &s.clones
	lastProgress := time.Now()
	var stall *time.Timer
	r.mu.Lock()
	stall = time.AfterFunc(20*time.Second, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.find(id) != c || c.state["phase"] != "running" || c.state["stalled"] == true || ctx.Err() != nil {
			return
		}
		if elapsed := time.Since(lastProgress); elapsed < 20*time.Second {
			stall.Reset(20*time.Second - elapsed)
			return
		}
		c.state["stalled"] = true
		r.advance(c)
	})
	r.mu.Unlock()
	progress := func(p cloneProgress) {
		r.mu.Lock()
		defer r.mu.Unlock()
		c.state["stage"], c.state["percent"], c.state["detail"], c.state["stalled"] = p.stage, p.percent, p.detail, false
		lastProgress = time.Now()
		stall.Reset(20 * time.Second)
		r.advance(c)
	}
	// The tracker reruns preparation against the current directory, including on retry.
	p, err := s.prepareClone(ctx, object{"remoteUrl": c.input.remote, "protocol": c.input.protocol, "destinationPath": c.input.dest})
	if err == nil {
		_, err = s.executeClone(ctx, p, 0, progress)
	}
	r.mu.Lock()
	stall.Stop()
	c.state["endedAt"], c.state["stalled"] = now(), false
	switch {
	case err == nil:
		c.state["phase"], c.state["percent"] = "done", 100
		c.retention = time.AfterFunc(30*time.Second, func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.find(id) == c {
				r.remove(c)
				r.publish()
			}
		})
	case ctx.Err() != nil:
		c.state["phase"] = "cancelled"
	default:
		var failure *rpcFailure
		msg := err.Error()
		if errors.As(err, &failure) {
			msg = rawString(failure.value, "detail")
		}
		c.state["phase"], c.state["error"] = "failed", clampProgressText(msg, 1000)
	}
	r.advance(c)
	r.mu.Unlock()
	if err == nil && ctx.Err() == nil {
		s.resolveIdentity(ctx, p.dest, true)
		if _, e := s.mutate(object{"type": "project.update", "commandId": "project-clone-done:" + id, "projectId": id}); e == nil {
			s.identities.invalidate(p.dest)
			s.identities.available(p.dest, true)
			s.assets.favicons.invalidate(p.dest)
			s.changedStatus(p.dest)
			s.notify("shell")
		}
	}
}

func (s *Server) projectCloneAction(ctx context.Context, id, action string) (bool, error) {
	r := &s.clones
	release, err := r.action(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	r.mu.Lock()
	c := r.find(id)
	if c == nil {
		r.mu.Unlock()
		return false, nil
	}
	phase := str(c.state, "phase")
	cancel, done := c.cancel, c.done
	r.mu.Unlock()
	switch action {
	case "projectClone.retry":
		if phase != "cancelled" && phase != "failed" {
			return false, nil
		}
		if err := discardPartialClone(c.input.dest); err != nil {
			return false, err
		}
		r.mu.Lock()
		c.state["phase"], c.state["stage"], c.state["startedAt"] = "running", "connecting", now()
		c.state["percent"], c.state["detail"], c.state["error"], c.state["endedAt"], c.state["stalled"] = nil, nil, nil, nil, false
		r.advance(c)
		r.mu.Unlock()
		s.launchProjectClone(c, id)
	default:
		discard := action == "discard"
		if !discard && (phase != "running" || cancel == nil) {
			return false, nil
		}
		if phase == "running" && cancel != nil {
			cancel()
			<-done
		}
		r.mu.Lock()
		complete := c.state["phase"] == "done"
		r.mu.Unlock()
		if !complete {
			_ = discardPartialClone(c.input.dest)
		}
		if discard {
			r.mu.Lock()
			r.remove(c)
			r.publish()
			r.mu.Unlock()
		}
	}
	return true, nil
}

func discardPartialClone(dest string) error {
	fail := func(detail string, cause object) error {
		e := cloneFailure("unknown", detail, cause)
		e.value["operation"] = "discardClone"
		return e
	}
	for attempt := 0; ; attempt++ {
		entries, err := os.ReadDir(dest)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fail("The clone destination could not be inspected.", clonePathCause(err, "readDirectory", "scandir", dest))
		}
		if len(entries) > 0 && !slices.ContainsFunc(entries, func(e os.DirEntry) bool { return e.Name() == ".git" }) {
			return fail("Destination path contains files that are not from the clone.", nil)
		}
		if dest == filepath.Dir(dest) {
			return fail("The partial clone could not be removed.", nil)
		}
		err = os.RemoveAll(dest)
		if err == nil {
			err = os.MkdirAll(dest, 0777)
		}
		if err == nil {
			return nil
		}
		if attempt == 5 {
			return fail("The partial clone could not be removed.", clonePathCause(err, "remove", "rm", dest))
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func (r *projectClones) checkoutPhase(id, dest string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c := r.find(id); c != nil && c.input.dest == dest {
		return str(c.state, "phase")
	}
	return ""
}

func (r *projectClones) launchBlock(id string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.find(id)
	if c == nil || c.state["phase"] == "done" {
		return ""
	}
	if c.state["phase"] == "running" {
		return "The repository is still being cloned."
	}
	return "The repository was not cloned. Retry the clone first."
}

func (c *socket) streamProjectClones(ctx context.Context, f rpcFrame, acks <-chan struct{}) {
	if !c.allowed(f.ID, "orchestration:read") {
		return
	}
	var window chunkWindow
	for {
		list, wake := c.clones.list()
		if !window.acquire(ctx, acks) || c.write(object{"_tag": "Chunk", "requestId": f.ID, "values": []any{list}}) != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-wake:
		}
	}
}
