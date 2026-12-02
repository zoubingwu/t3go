package server

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

var gitFetchEnvironment = []string{"GCM_INTERACTIVE=never", "GIT_ASKPASS=", "GIT_TERMINAL_PROMPT=0", "SSH_ASKPASS=", "SSH_ASKPASS_REQUIRE=never"}

var looseObjects = regexp.MustCompile("^[0-9a-f]{2}$")

type gitFetchState struct {
	until    time.Time
	failures int
	done     chan struct{}
}
type gitFetchPool struct {
	mu      sync.Mutex
	entries map[string]*gitFetchState
	slots   chan struct{}
}

func (s *Server) fetchInterval() time.Duration {
	settings, e := s.settings()
	if e != nil {
		return 30 * time.Second
	}
	legacy, _ := settings["automaticGitFetchInterval"].(float64)
	b, _ := settings["backgroundActivity"].(object)
	profile := rawString(b, "profile")
	custom := profile == "custom"
	overrides, _ := b["overrides"].(object)
	if custom {
		if n, ok := overrides["automaticGitFetchInterval"].(float64); ok {
			return time.Duration(n) * time.Millisecond
		}
		profile = rawString(b, "baseProfile")
	} else if (profile == "" || profile == "balanced") && len(overrides) == 0 && b["baseProfile"] == nil {
		return time.Duration(legacy) * time.Millisecond
	}
	switch profile {
	case "battery-saver":
		return 0
	case "performance":
		return 15 * time.Second
	default:
		return 30 * time.Second
	}
}
func (s *Server) fetchStatusUpstream(ctx context.Context, cwd, common, branch string) {
	if branch == "" || common == "" {
		return
	}
	remote := gitRead(ctx, cwd, "for-each-ref", "--format=%(upstream:remotename)", "refs/heads/"+branch)
	if remote == "" || remote == "." {
		return
	}
	p := &s.statusFetch
	key := common + "\x00" + remote
	p.mu.Lock()
	if p.entries == nil {
		p.entries = map[string]*gitFetchState{}
		p.slots = make(chan struct{}, 4)
	}
	f := p.entries[key]
	if f == nil {
		if len(p.entries) >= 2048 {
			var oldest string
			for k, v := range p.entries {
				if v.done == nil && (oldest == "" || v.until.Before(p.entries[oldest].until)) {
					oldest = k
				}
			}
			delete(p.entries, oldest)
		}
		f = &gitFetchState{}
		p.entries[key] = f
	}
	if time.Now().Before(f.until) {
		p.mu.Unlock()
		return
	}
	done := f.done
	if done == nil {
		done = make(chan struct{})
		f.done = done
		s.jobs.Add(1)
		go func() {
			defer s.jobs.Done()
			ok := false
			select {
			case p.slots <- struct{}{}:
				ok = s.fetchStatusObjects(s.ctx, cwd, common, remote)
				<-p.slots
			case <-s.ctx.Done():
			}
			p.mu.Lock()
			defer p.mu.Unlock()
			delay := 15 * time.Second
			if ok {
				f.failures = 0
			} else {
				f.failures++
				delay = min(time.Minute*15, time.Second*30<<min(f.failures-1, 5))
			}
			f.until = time.Now().Add(delay)
			f.done = nil
			close(done)
		}()
	}
	p.mu.Unlock()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	case <-ctx.Done():
	}
}

func (s *Server) fetchStatusObjects(ctx context.Context, cwd, common, remote string) bool {
	store := filepath.Join(common, "objects")
	private, e := os.MkdirTemp(store, "tmp_objdir-t3code-")
	if e != nil {
		return false
	}
	defer os.RemoveAll(private)
	quote := func(path string) string {
		if strings.HasPrefix(path, "\"") {
			return path
		}
		return "\"" + strings.NewReplacer("\\", "\\\\", "\"", "\\\"").Replace(path) + "\""
	}
	alternates := []string{quote(store)}
	for line := range strings.SplitSeq(gitRead(ctx, cwd, "--git-dir", common, "count-objects", "-v"), "\n") {
		if p, ok := strings.CutPrefix(line, "alternate: "); ok {
			alternates = append(alternates, quote(p))
		}
	}
	fetch := func(obj, mode string, config ...string) gitOutput {
		opt := gitOptions{limit: 1_000_000, env: append(slices.Clone(gitFetchEnvironment), "GIT_OBJECT_DIRECTORY="+obj, "GIT_ALTERNATE_OBJECT_DIRECTORIES="+strings.Join(alternates, string(os.PathListSeparator)))}
		args := append(config, "--git-dir", common, "fetch", mode, "--no-tags", "--no-write-fetch-head", "--", remote)
		return gitExec(ctx, cwd, 5*time.Minute, opt, args...)
	}
	o := fetch(private, "--dry-run")
	if o.code != 0 {
		return false
	}
	dirs, e := os.ReadDir(private)
	if e != nil {
		return false
	}
	for _, d := range dirs {
		dir := d.Name()
		if dir != "pack" && !looseObjects.MatchString(dir) {
			continue
		}
		files, e := os.ReadDir(filepath.Join(private, dir))
		if e != nil {
			return false
		}
		slices.SortStableFunc(files, func(a, b os.DirEntry) int {
			ai, bi := strings.HasSuffix(a.Name(), ".idx"), strings.HasSuffix(b.Name(), ".idx")
			if ai == bi {
				return 0
			}
			if ai {
				return 1
			}
			return -1
		})
		if e = os.MkdirAll(filepath.Join(store, dir), 0777); e != nil {
			return false
		}
		for _, f := range files {
			if strings.HasPrefix(f.Name(), "tmp_") {
				continue
			}
			dest := filepath.Join(store, dir, f.Name())
			if _, e = os.Stat(dest); e == nil {
				continue
			}
			if e = os.Rename(filepath.Join(private, dir, f.Name()), dest); e != nil {
				if _, e = os.Stat(dest); e != nil {
					return false
				}
			}
		}
	}
	if strings.TrimSpace(o.stderr) == "" {
		return true
	}
	sealed := filepath.Join(private, "sealed")
	if os.Mkdir(sealed, 0700) != nil || os.WriteFile(filepath.Join(sealed, "pack"), nil, 0600) != nil {
		return false
	}
	defer s.branches.slot(common).fetched.Store(true)
	return fetch(sealed, "--quiet", "-c", "fetch.unpackLimit=1").code == 0
}
