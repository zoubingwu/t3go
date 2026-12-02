package server

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fsnotify/fsnotify"
	"t3go/internal/workflows"
)

const workflowsOff = "Workflows are off on this server. Turn them on in its Settings → Labs → Workflows, or without a desktop, set \"workflowsEnabled\": true in userdata/settings.json in its T3 home (~/.t3 by default)."
const workflowNaming = "Name the file with letters, digits, dashes, underscores and dots, ending in .ts: for example release.ts."

var workflowFile = regexp.MustCompile(`^[A-Za-z0-9_][\w.-]*\.(ts|mts|js|mjs)$`)
var workflowCode = regexp.MustCompile(`^[^.].*\.(ts|mts|js|mjs)$`)

type definitionProblem = workflows.Problem
type definitionSet map[string][]workflows.Definition

type workflowCatalog struct {
	cleanups          sync.Map // run ID to cleanup completion
	journalReady      atomic.Bool
	runs              sync.Map // run ID to the current execution
	mu                sync.Mutex
	target, directory string
	single            bool
	settingsChanged   chan struct{}
	triggerChanges    chan struct{}
	changed           chan struct{}
	runChanges        chan struct{}
	runsChanged       chan struct{}
	active            *workflowFiles
}

type workflowFiles struct {
	opened               *workflowOpenedState
	hookStarts           map[string][]time.Time
	modules              map[*workflows.Module]bool
	engineLoaded         bool
	revision, generation int
	seen                 map[string]string
	good, pending        definitionSet
	broken               map[string]definitionProblem
	held                 map[string][]definitionProblem
	misnamed, standing   []definitionProblem
	summary              any
}

func (s *Server) startWorkflowCatalog() {
	w := &s.workflows
	target, ok := os.LookupEnv("T3CODE_WORKFLOWS")
	if !ok {
		target = filepath.Join(s.Base, "workflows")
	}
	w.target, _ = filepath.Abs(target)
	w.single = workflowFile.MatchString(filepath.Base(w.target))
	w.directory = w.target
	if w.single {
		w.directory = filepath.Dir(w.target)
	}
	w.settingsChanged = make(chan struct{}, 1)
	w.changed = make(chan struct{})
	w.runsChanged = make(chan struct{})
	w.runChanges = make(chan struct{}, 1)
	w.triggerChanges = make(chan struct{}, 1)
	s.jobs.Go(s.watchWorkflowTriggers)
	s.jobs.Go(s.watchWorkflowFiles)
}

func (s *Server) watchWorkflowFiles() {
	w := &s.workflows
	watcher, err := fsnotify.NewWatcher()
	var events <-chan fsnotify.Event
	var faults <-chan error
	if err == nil {
		defer watcher.Close()
		events, faults = watcher.Events, watcher.Errors
	}
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()
	publish := time.NewTimer(time.Hour)
	publish.Stop()
	defer publish.Stop()
	retry := time.NewTicker(15 * time.Second)
	defer retry.Stop()
	for {
		w.mu.Lock()
		files := s.currentWorkflowFiles()
		if watcher != nil {
			paths := watcher.WatchList()
			if files != nil && len(paths) == 0 {
				if watcher.Add(w.directory) == nil {
					s.reloadWorkflowFiles(s.ctx, files)
				}
			} else if files == nil && len(paths) > 0 {
				_ = watcher.Remove(w.directory)
			}
		}
		w.mu.Unlock()
		sweep := false
		select {
		case <-s.ctx.Done():
			return
		case <-w.runChanges:
			publish.Reset(100 * time.Millisecond)
			continue
		case <-publish.C:
			w.mu.Lock()
			close(w.runsChanged)
			w.runsChanged = make(chan struct{})
			w.mu.Unlock()
			continue
		case <-w.settingsChanged:
			continue
		case _, ok := <-events:
			if !ok {
				events = nil
			} else {
				timer.Reset(300 * time.Millisecond)
			}
			continue
		case _, ok := <-faults:
			if !ok {
				faults = nil
			} else {
				timer.Reset(300 * time.Millisecond)
			}
			continue
		case <-retry.C:
			sweep = true
		case <-timer.C:
		}
		w.mu.Lock()
		if f := s.currentWorkflowFiles(); f != nil {
			s.reloadWorkflowFiles(s.ctx, f)
			if sweep && f.hasDefinitions() {
				w.checkTriggers()
				s.expireWorkflowSignals()
				s.recoverWorkflowRuns(f.good.byTag())
			}
		}
		w.mu.Unlock()
	}
}

// Caller holds the catalog lock. A settings change starts a fresh catalog.
func (s *Server) currentWorkflowFiles() *workflowFiles {
	w := &s.workflows
	settings, _ := readSettingsData(s.settingsPath())
	if settings["workflowsEnabled"] != true {
		if w.active != nil {
			w.runs.Range(func(_, job any) bool { job.(*workflowJob).cancel(); return true })
			w.active.releaseModules(nil)
			w.active = nil
			w.notify()
		}
		return nil
	}
	if w.active == nil {
		_ = os.MkdirAll(w.directory, 0755)
		f := &workflowFiles{modules: map[*workflows.Module]bool{}, seen: map[string]string{}, good: definitionSet{}, pending: definitionSet{}, broken: map[string]definitionProblem{}, held: map[string][]definitionProblem{}}
		s.reloadWorkflowFiles(s.ctx, f)
		if !f.engineLoaded {
			_ = s.exportReaders.QueryRowContext(s.ctx, "SELECT EXISTS(SELECT 1 FROM workflow_runs)").Scan(&f.engineLoaded)
		}
		w.active = f
		w.notify()
	}
	return w.active
}

// All listeners move to the new catalog after a definition reload or Labs switch.
func (w *workflowCatalog) runUpdated() {
	select {
	case w.runChanges <- struct{}{}:
	default:
	}
}

func (w *workflowCatalog) notify() {
	w.checkTriggers()
	close(w.changed)
	w.changed = make(chan struct{})
}

func (w *workflowCatalog) entries() ([]string, error) {
	if w.single {
		_, err := os.Stat(w.target)
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return []string{filepath.Base(w.target)}, err
	}
	items, err := os.ReadDir(w.directory)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	names := make([]string, 0, len(items))
	for _, item := range items {
		names = append(names, item.Name())
	}
	return names, err
}

func (f *workflowFiles) load(ctx context.Context, path, name string) workflows.Result {
	f.generation++
	return workflows.Evaluate(ctx, path, name, f.generation)
}

func (s *Server) reloadWorkflowFiles(ctx context.Context, f *workflowFiles) bool {
	w := &s.workflows
	defer func() {
		keep := map[*workflows.Module]bool{}
		for _, files := range []definitionSet{f.good, f.pending} {
			for _, defs := range files {
				for _, d := range defs {
					keep[d.Module] = true
				}
			}
		}
		f.releaseModules(keep)
	}()
	names, err := w.entries()
	if err != nil {
		return false
	}
	var misnamed []definitionProblem
	changed := false
	for _, name := range names {
		if !workflowFile.MatchString(name) {
			if workflowCode.MatchString(name) {
				misnamed = append(misnamed, definitionProblem{File: name, Message: "It is not loaded. " + workflowNaming})
			}
			continue
		}
		file := filepath.Join(w.directory, name)
		data, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		source := string(data)
		if prev, ok := f.seen[name]; ok && prev == source {
			continue
		}
		f.generation++
		r, module := workflows.Load(s.ctx, file, name, f.generation)
		if module != nil {
			f.modules[module] = true
		}
		if ctx.Err() != nil {
			return false
		}
		f.seen[name] = source
		changed = true
		if r.Problem != nil {
			f.broken[name] = *r.Problem
			delete(f.pending, name)
			continue
		}
		delete(f.broken, name)
		f.pending[name] = r.Definitions
	}
	for name := range f.seen {
		if _, found := slices.BinarySearch(names, name); !found {
			delete(f.seen, name)
			delete(f.broken, name)
			f.pending[name] = nil
			changed = true
		}
	}
	renamed := !slices.Equal(f.misnamed, misnamed)
	f.misnamed = misnamed
	if !changed && len(f.held) == 0 && len(f.standing) == 0 {
		if renamed {
			f.report()
			w.notify()
		}
		return true
	}
	runs, err := s.unfinishedWorkflowVersions(ctx, f)
	if err != nil {
		return false
	}
	f.reconcile(runs)
	f.hookStarts = make(map[string][]time.Time)
	f.opened = &workflowOpenedState{last: map[string]time.Time{}, declined: map[string]bool{}, watches: map[string]workflowWatchClock{}}
	if f.hasDefinitions() {
		f.engineLoaded = true
		s.expireWorkflowSignals()
		s.recoverWorkflowRuns(f.good.byTag())
	}
	f.report()
	w.notify()
	return true
}

func (f *workflowFiles) releaseModules(keep map[*workflows.Module]bool) {
	for module := range f.modules {
		if !keep[module] {
			module.Release()
			delete(f.modules, module)
		}
	}
}

func (files definitionSet) byTag() map[string]workflows.Definition {
	result := map[string]workflows.Definition{}
	for _, defs := range files {
		for _, d := range defs {
			result[d.Tag] = d
		}
	}
	return result
}

func (f *workflowFiles) hasDefinitions() bool {
	for _, tags := range f.good {
		if len(tags) > 0 {
			return true
		}
	}
	return false
}

func (s *Server) unfinishedWorkflowVersions(ctx context.Context, f *workflowFiles) ([]string, error) {
	if !f.hasDefinitions() {
		return nil, nil
	}
	rows, err := s.exportReaders.QueryContext(ctx, "SELECT workflow || '@' || version FROM workflow_runs WHERE ended_at IS NULL ORDER BY rowid")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var runs []string
	for rows.Next() {
		var tag string
		if err := rows.Scan(&tag); err != nil {
			return nil, err
		}
		runs = append(runs, tag)
	}
	return runs, rows.Err()
}

func (f *workflowFiles) report() {
	f.revision++
	var problems []definitionProblem
	for _, name := range slices.Sorted(maps.Keys(f.broken)) {
		problems = append(problems, f.broken[name])
	}
	for _, name := range slices.Sorted(maps.Keys(f.held)) {
		problems = append(problems, f.held[name]...)
	}
	problems = append(problems, f.misnamed...)
	problems = append(problems, f.standing...)
	var lines []string
	for _, p := range problems {
		message := p.Message
		if p.File != "" {
			message = p.File + ": " + message
		}
		lines = append(lines, message)
	}
	f.summary = nil
	if len(lines) > 0 {
		f.summary = strings.Join(lines, "\n")
	}
}

func (f *workflowFiles) problems(name string) []definitionProblem {
	p := []definitionProblem{}
	if broken, ok := f.broken[name]; ok {
		p = append(p, broken)
	}
	return append(p, f.held[name]...)
}

func (w *workflowCatalog) read(f *workflowFiles) object {
	files := []object{}
	problems := []definitionProblem{}
	out := object{"directory": w.directory, "single": w.single, "files": files, "problems": problems, "revision": 0, "problem": nil}
	if f == nil {
		out["problems"] = []definitionProblem{{Message: workflowsOff}}
		return out
	}
	names, _ := w.entries()
	for _, name := range names {
		if !workflowFile.MatchString(name) {
			continue
		}
		data, _ := os.ReadFile(filepath.Join(w.directory, name))
		tags := make([]string, 0, len(f.good[name]))
		for _, d := range f.good[name] {
			tags = append(tags, d.Tag)
		}
		files = append(files, object{"name": name, "source": string(data), "workflows": tags, "problems": f.problems(name)})
	}
	problems = append(problems, f.misnamed...)
	problems = append(problems, f.standing...)
	for _, name := range slices.Sorted(maps.Keys(f.held)) {
		if _, ok := slices.BinarySearch(names, name); !ok {
			problems = append(problems, f.held[name]...)
		}
	}
	out["files"], out["problems"], out["revision"], out["problem"] = files, problems, f.revision, f.summary
	return out
}

func workflowRefusal(message string) object {
	return object{"changed": false, "problems": []definitionProblem{{Message: message}}}
}

func (s *Server) workflowDefinition(ctx context.Context, method string, input object) (object, error) {
	w := &s.workflows
	w.mu.Lock()
	defer w.mu.Unlock()
	f := s.currentWorkflowFiles()
	if method == "workflows.getDefinition" {
		return w.read(f), nil
	}
	if f == nil {
		return workflowRefusal(workflowsOff), nil
	}
	name, source := rawString(input, "name"), rawString(input, "source")
	remove := method == "workflows.deleteDefinition"
	if w.single && (remove || name != filepath.Base(w.target)) {
		return workflowRefusal("This server reads its workflows from " + w.target + " alone."), nil
	}
	if !workflowFile.MatchString(name) {
		return workflowRefusal(workflowNaming), nil
	}
	file := filepath.Join(w.directory, name)
	next := maps.Clone(f.good)
	if remove {
		delete(next, name)
	} else {
		draft, err := os.CreateTemp(w.directory, "."+name+".check-*"+filepath.Ext(name))
		if err != nil {
			return workflowRefusal("Could not write in " + w.directory + ": " + err.Error()), nil
		}
		defer os.Remove(draft.Name())
		_, err = draft.WriteString(source)
		closed := draft.Close()
		if err == nil {
			err = closed
		}
		if err != nil {
			return workflowRefusal("Could not write in " + w.directory + ": " + err.Error()), nil
		}
		r := f.load(ctx, draft.Name(), name)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if r.Problem != nil {
			return object{"changed": false, "problems": []definitionProblem{*r.Problem}}, nil
		}
		next[name] = r.Definitions
	}
	runs, err := s.unfinishedWorkflowVersions(ctx, f)
	if err != nil {
		return nil, err
	}
	conflicts := workflowConflicts(next, f.good, runs)
	if len(conflicts) > 0 {
		var problems []definitionProblem
		for _, c := range conflicts {
			problems = append(problems, c.problem)
		}
		return object{"changed": false, "problems": problems}, nil
	}
	if remove {
		if err := os.Remove(file); err != nil {
			cause := reviewFileCause(err, "remove", file)
			return workflowRefusal("Could not delete " + name + ": " + str(cause, "message") + ": " + str(fileCause(err, "lstat", file), "message")), nil
		}
	} else if err := writeFileAtomically(file, []byte(source), 0); err != nil {
		return workflowRefusal("Could not write " + file + ": " + err.Error()), nil
	}
	if !s.reloadWorkflowFiles(s.ctx, f) {
		return object{"changed": true, "problems": []definitionProblem{{Message: w.directory + " could not be read just now, so the change does not run yet."}}}, nil
	}
	return object{"changed": true, "problems": append(f.problems(name), f.standing...)}, nil
}
