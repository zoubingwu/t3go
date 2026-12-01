package server

import (
	"context"
	"os"
	"path/filepath"
	"sync"
)

type workspaceUse struct {
	cwd     string
	restore bool
}
type workspaceReservations struct {
	mu      sync.Mutex
	active  map[*workspaceUse]bool
	changed chan struct{}
}

func reservationPath(path string) string {
	real, err := filepath.EvalSymlinks(path)
	if err == nil {
		return real
	}
	if parent := filepath.Dir(path); os.IsNotExist(err) && parent != path {
		return filepath.Join(reservationPath(parent), filepath.Base(path))
	}
	return filepath.Clean(path)
}

func (r *workspaceReservations) acquire(ctx context.Context, path string, restore bool) (func(), error) {
	use := &workspaceUse{reservationPath(path), restore}
	for {
		r.mu.Lock()
		if r.active == nil {
			r.active = map[*workspaceUse]bool{}
			r.changed = make(chan struct{})
		}
		var wait chan struct{}
		for other := range r.active {
			if (restore || other.restore) && (inDirectory(use.cwd, other.cwd) || inDirectory(other.cwd, use.cwd)) {
				wait = r.changed
				break
			}
		}
		if wait == nil {
			r.active[use] = true
			r.mu.Unlock()
			return sync.OnceFunc(func() {
				r.mu.Lock()
				delete(r.active, use)
				close(r.changed)
				r.changed = make(chan struct{})
				r.mu.Unlock()
			}), nil
		}
		r.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}
