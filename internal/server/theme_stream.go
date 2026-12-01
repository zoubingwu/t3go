package server

import (
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
)

type themeCatalog struct {
	mu     sync.Mutex
	themes []object
}

func themeEvent(themes []object) object {
	return object{"version": 1, "type": "environmentThemesUpdated", "payload": object{"themes": themes}}
}

// Holding the catalog lock through publication keeps a new subscriber's first list
// ahead of any subsequent changes.
func (s *Server) refreshThemesLocked() {
	themes := publishedThemes(filepath.Join(s.dir, "themes"), themeWarning)
	if !reflect.DeepEqual(themes, s.themes.themes) {
		s.themes.themes = themes
		s.publishConfig(themeEvent(themes))
	}
}

func (s *Server) watchThemes() {
	dir := filepath.Join(s.dir, "themes")
	_ = os.MkdirAll(dir, 0777)
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return
	}
	parent := filepath.Dir(dir)
	_ = w.Add(parent)
	var target string
	var previous os.FileInfo
	watchTarget := func() bool {
		actual, _ := filepath.EvalSymlinks(dir)
		info, _ := os.Stat(dir)
		if actual == target && (previous == nil && info == nil || previous != nil && info != nil && os.SameFile(info, previous)) {
			return false
		}
		if target != "" && target != parent {
			_ = w.Remove(target)
		}
		target, previous = actual, info
		if info != nil && info.IsDir() && actual != parent {
			if err := w.Add(actual); err != nil {
				previous = nil
			}
		}
		return true
	}
	watchTarget()
	s.jobs.Go(func() {
		defer w.Close()
		timer := time.NewTimer(100 * time.Millisecond)
		defer timer.Stop()
		// Check the identity in case a symlink target or one of its ancestors moves.
		probe := time.NewTicker(time.Second)
		defer probe.Stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case _, ok := <-w.Errors:
				if !ok {
					return
				}
				timer.Reset(100 * time.Millisecond)
			case <-probe.C:
				if watchTarget() {
					timer.Reset(100 * time.Millisecond)
				}
			case ev, ok := <-w.Events:
				if !ok {
					return
				}
				if ev.Name == dir || ev.Name == target || target != "" && filepath.Dir(ev.Name) == target {
					watchTarget()
					timer.Reset(100 * time.Millisecond)
				}
			case <-timer.C:
				s.themes.mu.Lock()
				s.refreshThemesLocked()
				s.themes.mu.Unlock()
			}
		}
	})
}
