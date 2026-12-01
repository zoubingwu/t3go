package server

import (
	"context"
	"maps"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type checkpointFolder struct {
	path, identity, label string
}

func (s *Server) checkpointFolders(project, worktree string) []checkpointFolder {
	root, stored, found, cause := s.storedFolderProject(project)
	var folders []checkpointFolder
	switch {
	case worktree != "":
		got, err := s.taskFolder(worktree)
		if err != nil {
			return nil
		}
		task := asObject(got["taskFolder"])
		if task != nil {
			taken := map[string]bool{}
			for _, v := range arrayField(task, "repositories") {
				r := asObject(v)
				f := checkpointFolder{rawString(r, "worktreePath"), rawString(r, "repositoryPath"), rawString(r, "name")}
				taken[f.path], taken[f.identity] = true, true
				folders = append(folders, f)
			}
			anchor := rawString(task, "anchor")
			if found && cause == nil {
				for _, v := range projectFolders(root, stored) {
					f := asObject(v)
					id := rawString(f, "path")
					rel, err := filepath.Rel(anchor, id)
					if err != nil || !filepath.IsLocal(rel) || taken[id] {
						continue
					}
					path := filepath.Join(rawString(task, "root"), rel)
					if taken[path] || !folderExists(filepath.Join(path, ".git")) {
						continue
					}
					cwd, real := realOrClean(worktree), realOrClean(path)
					if real != cwd && inDirectory(cwd, real) {
						folders = append(folders, checkpointFolder{path, id, rawString(f, "name")})
					}
				}
			}
		}
	case !found || cause != nil:
		return nil
	default:
		for _, v := range projectFolders(root, stored) {
			f := asObject(v)
			p := rawString(f, "path")
			if folderState(p) == "git" {
				folders = append(folders, checkpointFolder{p, p, rawString(f, "name")})
			}
		}
	}
	own := worktree
	if own == "" {
		own = root
	}
	id := root
	if id == "" {
		id = own
	}
	roots := append([]checkpointFolder{{own, id, ""}}, folders...)
	visited := map[string]bool{}
	for _, f := range roots {
		visited[realOrClean(f.path)] = true
	}
	left := 32
	var submodules func(checkpointFolder)
	submodules = func(parent checkpointFolder) {
		for _, rel := range orderedModulePaths(filepath.Join(parent.path, ".gitmodules")) {
			path := resolveFrom(parent.path, rel)
			real := realOrClean(path)
			if left == 0 || visited[real] || !inDirectory(parent.path, path) || !inDirectory(realOrClean(parent.path), real) || !folderExists(filepath.Join(path, ".git")) {
				continue
			}
			visited[real] = true
			left--
			f := checkpointFolder{path, resolveFrom(parent.identity, rel), filepath.Base(path)}
			folders = append(folders, f)
			submodules(f)
		}
	}
	for _, f := range roots {
		submodules(f)
	}
	return folders
}

type captureScope struct {
	record  object
	exclude []string
}

func (s *Server) captureScopes(root object, project, worktree string, side bool) []captureScope {
	scopes := []captureScope{{record: root}}
	if side {
		return scopes
	}
	for _, f := range s.checkpointFolders(project, worktree) {
		p := maps.Clone(root)
		p["id"] = "checkpoint-scope:thread:" + launchIDPart(rawString(root, "threadId")) + ":name:" + launchIDPart("repository:"+f.identity)
		p["parentScopeId"], p["kind"], p["ordinalWithinParent"], p["advancesAppRunCount"] = root["id"], "manual", 1, false
		p["cwd"], p["label"], p["repositoryPath"] = f.path, f.label, f.identity
		scopes = append(scopes, captureScope{record: p})
	}
	setCheckpointExclusions(scopes)
	return scopes
}

func setCheckpointExclusions(scopes []captureScope) {
	if len(scopes) < 2 {
		return
	}
	paths := make([]string, len(scopes))
	for i, s := range scopes {
		paths[i] = realOrClean(rawString(s.record, "cwd"))
	}
	for i, outer := range paths {
		seen := modulePaths(filepath.Join(outer, ".gitmodules"))
		for _, inner := range paths {
			rel, err := filepath.Rel(outer, inner)
			if err != nil || rel == "." || !filepath.IsLocal(rel) {
				continue
			}
			rel = filepath.ToSlash(rel)
			if !seen[rel] {
				seen[rel] = true
				scopes[i].exclude = append(scopes[i].exclude, rel)
			}
		}
	}
}

type workspaceCaptureLock struct {
	gate  chan struct{}
	users int
}
type workspaceCaptureLocks struct {
	mu    sync.Mutex
	paths map[string]*workspaceCaptureLock
}

func (locks *workspaceCaptureLocks) acquire(ctx context.Context, cwd string) (func(), error) {
	locks.mu.Lock()
	if locks.paths == nil {
		locks.paths = make(map[string]*workspaceCaptureLock)
	}
	lock := locks.paths[cwd]
	if lock == nil {
		lock = &workspaceCaptureLock{gate: make(chan struct{}, 1)}
		locks.paths[cwd] = lock
	}
	lock.users++
	locks.mu.Unlock()
	drop := func() {
		locks.mu.Lock()
		lock.users--
		if lock.users == 0 {
			delete(locks.paths, cwd)
		}
		locks.mu.Unlock()
	}
	select {
	case lock.gate <- struct{}{}:
		return sync.OnceFunc(func() { <-lock.gate; drop() }), nil
	case <-ctx.Done():
		drop()
		return nil, ctx.Err()
	}
}
func (locks *workspaceCaptureLocks) with(ctx context.Context, cwd string, visit func()) {
	release, err := locks.acquire(ctx, cwd)
	if err != nil {
		return
	}
	defer release()
	if ctx.Err() == nil {
		visit()
	}
}

func (s *Server) eachCaptureScope(ctx context.Context, scopes []captureScope, visit func(int, captureScope)) {
	var group sync.WaitGroup
	slots := make(chan struct{}, 6)
	for i, scope := range scopes {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			group.Wait()
			return
		}
		group.Go(func() {
			defer func() { <-slots }()
			s.captureLocks.with(ctx, realOrClean(rawString(scope.record, "cwd")), func() { visit(i, scope) })
		})
	}
	group.Wait()
}

type repositoryBaseline struct {
	ordinal int
	head    string
	at      int64
}

func cleanCheckpointHead(ctx context.Context, cwd string) string {
	o := gitExec(ctx, cwd, 5*time.Second, gitOptions{limit: 4096}, "-c", "core.fsmonitor=false", "status", "--porcelain=v2", "--branch", "--untracked-files=normal", "--ignore-submodules=none")
	if o.code != 0 || o.outputClipped {
		return ""
	}
	head := ""
	for l := range strings.SplitSeq(strings.TrimSuffix(o.stdout, "\n"), "\n") {
		if !strings.HasPrefix(l, "# ") {
			return ""
		}
		if s, ok := strings.CutPrefix(l, "# branch.oid "); ok && (len(s) == 40 || len(s) == 64) {
			head = s
		}
	}
	if head == "" {
		return ""
	}
	rows, err := checkpointGit(ctx, cwd, gitOptions{}, "ls-files", "-v", "-z")
	if err != nil {
		return ""
	}
	for row := range strings.SplitSeq(rows, "\x00") {
		if len(row) > 0 && (row[0] == 'S' || row[0] >= 'a' && row[0] <= 'z') {
			return ""
		}
	}
	return head
}

func captureHeadRef(ctx context.Context, cwd, ref, head string, at int64) error {
	opt := gitOptions{env: checkpointIdentity()}
	if at > 0 {
		opt.env = append(opt.env, "GIT_COMMITTER_DATE=@"+strconv.FormatInt(at, 10)+" +0000")
	}
	message := "t3 checkpoint ref=" + ref + checkpointHeadMoves(ctx, cwd).mark(head, at)
	oid, err := checkpointGit(ctx, cwd, opt, checkpointDurableArgs("commit-tree", head+"^{tree}", "-p", head, "-m", message)...)
	if err != nil {
		return err
	}
	return publishCheckpointRef(ctx, cwd, ref, oid)
}

func (s *Server) snapshotRepository(ctx context.Context, t *checkpointTarget, scope captureScope, ts string) []threadChange {
	id, cwd := rawString(scope.record, "id"), rawString(scope.record, "cwd")
	previous := max(0, t.ordinal-1)
	head := cleanCheckpointHead(ctx, cwd)
	settled := repositoryBaseline{t.ordinal, head, time.Now().Unix()}
	old, _ := s.checkpointStates.Load(id)
	state, known := old.(repositoryBaseline)
	known = known && state.ordinal == previous
	if known && head != "" && head == state.head {
		s.checkpointStates.Store(id, settled)
		return nil
	}
	ref := checkpointRef(id, previous)
	if checkpointRefStatus(ctx, cwd, ref) != "ready" {
		if known && state.head != "" {
			_ = captureHeadRef(ctx, cwd, ref, state.head, state.at)
		} else if head != "" {
			s.checkpointStates.Store(id, settled)
			return nil
		}
	}
	changes, p, failed := t.snapshot(ctx, ts, scope, head)
	if p["status"] == "ready" {
		s.checkpointStates.Store(id, settled)
		if !failed && len(arrayField(p, "files")) == 0 && (len(changes) == 1 || changes[0].payload["status"] == "ready") {
			return nil
		}
	} else {
		s.checkpointStates.Delete(id)
	}
	recorded := t.recorded[id]
	if recorded != nil {
		if recorded["label"] == scope.record["label"] && recorded["cwd"] == cwd {
			return changes
		}
		for _, k := range []string{"runId", "nodeId", "createdAt"} {
			scope.record[k] = recorded[k]
		}
	}
	meta := changeMeta(t.run["id"], t.node["id"], t.run["providerInstanceId"], nil)
	return append([]threadChange{{"checkpoint-scope.created", ts, scope.record, meta, nil}}, changes...)
}
