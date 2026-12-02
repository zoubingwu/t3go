package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"hash/maphash"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

func (s *Server) createTaskWorktree(ctx context.Context, r gitInput, allow bool) (object, error) {
	p, err := s.taskPlan(ctx, r.cwd)
	if err != nil {
		return nil, taskActionError(r.cwd, "create", err)
	}
	if p == nil {
		return nil, nil
	}
	settings, err := s.settings()
	if err != nil {
		return nil, taskActionError(r.cwd, "create", err)
	}
	return s.createPlannedWorktree(ctx, p, r, allow, settings, taskStartsFromOrigin(settings, p.ProjectID), cmp.Or(r.baseRef, r.name))
}

func (s *Server) createPlannedWorktree(ctx context.Context, p *taskPlan, r gitInput, allow bool, settings object, origin bool, requestedBase string) (object, error) {
	parent := worktreeDirectory(s, settings)
	if parent == "" {
		return nil, taskActionError(r.cwd, "create", errors.New("The worktree location must be an absolute folder on this machine, not a drive root. Change it in Settings → Worktrees."))
	}
	branch, err := p.branch(ctx, r.newRef)
	if err != nil {
		return nil, taskActionError(r.cwd, "create", err)
	}
	if err = p.claim(parent, branch); err != nil {
		return nil, taskActionError(r.cwd, "create", err)
	}
	slot := &s.taskLeases[maphash.String(gitSlotSeed, p.Root)%uint64(len(s.taskLeases))]
	slot.Lock()
	defer slot.Unlock()
	if err = s.putTask(p.taskCheckout); err != nil {
		_ = os.Remove(p.Root)
		return nil, taskActionError(r.cwd, "create", err)
	}
	base := requestedBase
	made := map[string]bool{}
	layoutStarted := false
	text, err := s.layoutText(p.taskCheckout, "create", allow)
	if err == nil {
		if text != "" {
			err = s.createWithLayout(ctx, p, branch, base, text, allow, made, &layoutStarted)
		} else {
			err = s.createTaskCheckouts(ctx, p, r, branch, base, settings, origin, made)
		}
	}
	if err == nil {
		err = s.putTask(p.taskCheckout)
	}
	if err != nil {
		cleanup := context.WithoutCancel(ctx)
		_ = s.putTask(p.taskCheckout)
		_ = s.clearTaskFolder(cleanup, &p.taskCheckout, true, allow, layoutStarted, branch, nil)
		if text == "" || layoutStarted {
			for cwd := range made {
				gitRun(cleanup, cwd, 10*time.Second, "worktree", "prune")
				gitRun(cleanup, cwd, 10*time.Second, "branch", "-D", "--", branch)
			}
		}
		return nil, taskActionError(r.cwd, "create", err)
	}
	p.createdBranches = made
	p.laidOutByProject = layoutStarted
	return object{"worktree": object{"path": p.ProjectPath, "refName": branch}}, nil
}

func (s *Server) createTaskCheckouts(ctx context.Context, p *taskPlan, r gitInput, branch, base string, settings object, origin bool, made map[string]bool) error {
	r.newRef = branch
	if p.ProjectIsWorktree {
		if r.baseRef == "" {
			r.baseRef = base
		}
		if err := createGitWorktree(ctx, r, p.ProjectPath, submoduleSetting(settings, p.ProjectID)); err != nil {
			if taskOwnsFailedCheckout(context.WithoutCancel(ctx), r.cwd, p.ProjectPath, branch, err) {
				made[r.cwd] = true
			}
			return err
		}
		made[r.cwd] = true
	} else if err := linkTaskProject(p.ProjectRoot, p.ProjectPath, p.Root, p.tracked); err != nil {
		return err
	}
	// A parent checkout can provide a nested repository. Only peers can start together.
	levels := make([][]taskRepository, len(p.selected))
	for _, repo := range p.selected {
		depth := 0
		for _, other := range p.selected {
			if other.Path != repo.Path && inDirectory(other.Path, repo.Path) {
				depth++
			}
		}
		levels[depth] = append(levels[depth], repo)
	}
	type checkoutResult struct {
		index                        int
		repo                         taskRepository
		created, skipped, fromOrigin bool
		err                          error
	}
	finished := 0
	var skipped []string
	permits := make(chan struct{}, 4)
	for _, level := range levels {
		results := make(chan checkoutResult, len(level))
		for i, repo := range level {
			if slices.ContainsFunc(skipped, func(parent string) bool { return inDirectory(parent, repo.Path) }) {
				results <- checkoutResult{index: i, repo: repo, skipped: true}
				continue
			}
			go func() {
				permits <- struct{}{}
				defer func() { <-permits }()
				repo.Checkout = p.mapped(repo.Path)
				result := checkoutResult{index: i, repo: repo}
				if !safeTaskDestination(p.Root, repo.Checkout) || taskOccupied(repo.Checkout) {
					result.skipped = true
				} else {
					result.err = os.MkdirAll(filepath.Dir(repo.Checkout), 0755)
					if result.err == nil {
						start, baseRef, err := taskBranchStart(ctx, repo.Path, base, origin)
						if err != nil {
							result.err = err
							results <- result
							return
						}
						result.fromOrigin = strings.HasPrefix(baseRef, "refs/remotes/") && start != baseRef
						input := gitInput{cwd: repo.Path, name: start, baseRef: baseRef, newRef: branch}
						result.err = createGitWorktree(ctx, input, repo.Checkout, submoduleSetting(settings, ""))
						result.created = result.err == nil || taskOwnsFailedCheckout(context.WithoutCancel(ctx), repo.Path, repo.Checkout, branch, result.err)
					}
				}
				results <- result
			}()
		}
		failures := make([]error, len(level))
		for range level {
			result := <-results
			if result.err == nil && r.setup != nil {
				finished++
				r.setup.checkoutDetail(fmt.Sprintf("%s (%d of %d)", result.repo.Name, finished, len(p.selected)))
			}
			if result.created {
				p.repositoriesStartedFromOrigin = p.repositoriesStartedFromOrigin || result.fromOrigin
				made[result.repo.Path] = true
				p.Repositories = append(p.Repositories, result.repo)
			}
			if result.skipped {
				skipped = append(skipped, result.repo.Path)
			}
			failures[result.index] = result.err
		}
		for _, err := range failures {
			if err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

func taskOwnsFailedCheckout(ctx context.Context, cwd, path, branch string, err error) bool {
	var f *rpcFailure
	if errors.As(err, &f) && rawString(f.value, "operation") == "GitVcsDriver.createWorktree.createBranch" {
		return false
	}
	return registeredTaskWorktree(ctx, cwd, path) && gitRead(ctx, path, "symbolic-ref", "--quiet", "HEAD") == "refs/heads/"+branch
}
func safeTaskDestination(root, path string) bool {
	if !inDirectory(root, path) {
		return false
	}
	for p := path; p != root; p = filepath.Dir(p) {
		info, err := os.Lstat(p)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return false
		}
		if err == nil && info.Mode()&os.ModeSymlink != 0 {
			return false
		}
	}
	return true
}
func taskOccupied(path string) bool {
	entries, err := os.ReadDir(path)
	return err != nil && !errors.Is(err, os.ErrNotExist) || len(entries) > 0
}
func (s *Server) createWithLayout(ctx context.Context, p *taskPlan, branch, base, text string, allow bool, made map[string]bool, started *bool) error {
	prepare := func() {
		var sources []string
		if p.ProjectIsWorktree {
			sources = append(sources, p.ProjectRoot)
		}
		for _, r := range p.tracked {
			sources = append(sources, r.Path)
		}
		for _, source := range sources {
			if !taskHasCommit(ctx, source, "refs/heads/"+branch) {
				made[source] = true
			}
		}
	}
	var selected []string
	for _, r := range p.selected {
		selected = append(selected, r.Path)
	}
	runErr := s.runTaskLayout(ctx, p.taskCheckout, "create", text, branch, base, selected, allow, prepare, started)
	var refused []string
	for _, repo := range p.tracked {
		repo.Checkout = p.mapped(repo.Path)
		if !folderExists(filepath.Join(repo.Checkout, ".git")) {
			continue
		}
		if err := adoptTaskRepo(ctx, repo, branch); err != nil {
			refused = append(refused, err.Error())
			continue
		}
		repo.Name = filepath.Base(repo.Path)
		p.Repositories = append(p.Repositories, repo)
	}
	if runErr != nil {
		return runErr
	}
	if !folderExists(p.ProjectPath) {
		return fmt.Errorf("The project's worktree layout command left no folder at %s.", p.ProjectPath)
	}
	p.ProjectIsWorktree = p.ProjectIsWorktree && folderExists(filepath.Join(p.ProjectPath, ".git"))
	if p.ProjectIsWorktree {
		if err := adoptTaskRepo(ctx, taskRepository{Path: p.ProjectRoot, Checkout: p.ProjectPath}, branch); err != nil {
			refused = append(refused, err.Error())
		}
	}
	if len(refused) > 0 {
		return errors.New("The project's worktree layout command must make each checkout with git worktree add on the thread's branch: " + strings.Join(refused, "; ") + ".")
	}
	return nil
}

func taskStartsFromOrigin(settings object, project string) bool {
	origin, _ := settings["newWorktreesStartFromOrigin"].(bool)
	if v, ok := asObject(asObject(settings["projectSettingsOverrides"])[project])["newWorktreesStartFromOrigin"].(bool); ok {
		origin = v
	}
	return origin
}
