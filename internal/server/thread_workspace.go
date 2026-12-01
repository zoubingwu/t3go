package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

type launchWorkspace struct {
	s                                     *Server
	project, title, root, command, thread string
	strategy                              object
	files                                 *attachmentClaim
}

func (w launchWorkspace) refuse(tag, msg string) error {
	return &rpcFailure{object{"_tag": "OrchestrationV2ThreadLaunchError", "commandId": w.command, "projectId": w.project, "message": msg, "cause": namedCause(tag, msg, nil)}}
}

func (w launchWorkspace) plan(ctx context.Context) (*taskPlan, error) {
	plan, err := w.s.selectedTaskPlan(ctx, w.project, w.title, arrayField(w.strategy, "repositories"))
	if err != nil {
		return nil, w.refuse("TaskFolderError", err.Error())
	}
	return plan, nil
}
func (w launchWorkspace) check(ctx context.Context) error {
	plan, err := w.plan(ctx)
	if err != nil {
		return err
	}
	if plan != nil && !plan.ProjectIsWorktree {
		return nil
	}
	if gitRead(ctx, w.root, "rev-parse", "--show-toplevel") == "" {
		return w.refuse("ThreadLaunchNotRepositoryError", fmt.Sprintf("Project %q (%s) is not a Git repository.", w.title, w.root))
	}
	base, name := rawString(w.strategy, "baseRef"), rawString(w.strategy, "branch")
	commit := base
	if base == "-" {
		commit = "@{-1}"
	}
	if !strings.HasPrefix(base, ":") && !taskHasCommit(ctx, w.root, commit) && taskHasCommit(ctx, w.root, "HEAD") {
		found := false
		for _, remote := range strings.Split(gitRead(ctx, w.root, "remote"), "\n") {
			if remote != "" && taskHasCommit(ctx, w.root, "refs/remotes/"+remote+"/"+base) {
				found = true
				break
			}
		}
		if !found && w.strategy["startFromOrigin"] == true {
			_, _, found = w.remoteBase(ctx, base)
		}
		if !found {
			return w.refuse("ThreadLaunchBaseRefError", fmt.Sprintf("Base ref %q does not resolve to a commit in project %q (%s).", base, w.title, w.root))
		}
	}
	if name == "" {
		return nil
	}
	names := strings.Split(gitRead(ctx, w.root, "for-each-ref", "--format=%(refname:strip=2)", "refs/heads"), "\n")
	if slices.Contains(names, name) {
		return w.refuse("ThreadLaunchBranchExistsError", fmt.Sprintf("Branch %q already exists in project %q.", name, w.title))
	}
	if !temporaryTaskBranch.MatchString(name) {
		for _, n := range names {
			if n != "" && (strings.HasPrefix(name, n+"/") || strings.HasPrefix(n, name+"/")) {
				return w.refuse("ThreadLaunchBranchConflictError", fmt.Sprintf("Branch %q cannot be created in project %q: branch %q exists.", name, w.title, n))
			}
		}
	}
	return nil
}

func (w launchWorkspace) remoteBase(ctx context.Context, base string) (string, string, bool) {
	remote := primaryWorktreeRemote(ctx, w.root)
	short := strings.TrimPrefix(base, "refs/heads/")
	for _, r := range strings.Split(gitRead(ctx, w.root, "remote"), "\n") {
		if r == "" {
			continue
		}
		input := strings.TrimPrefix(base, "refs/remotes/")
		if n, ok := strings.CutPrefix(input, r+"/"); ok {
			remote = r
			short = n
			break
		}
	}
	if tracking := gitRead(ctx, w.root, "config", "--get", "branch."+short+".remote"); tracking != "" && tracking != "." {
		if merge := gitRead(ctx, w.root, "config", "--get", "branch."+short+".merge"); strings.HasPrefix(merge, "refs/heads/") {
			remote = tracking
			short = strings.TrimPrefix(merge, "refs/heads/")
		}
	}
	if remote == "" || gitRun(ctx, w.root, time.Second*5, "check-ref-format", "refs/heads/"+short).code != 0 {
		return "", "", false
	}
	target := "refs/remotes/" + remote + "/" + short
	if gitRun(ctx, w.root, time.Minute, "fetch", "--no-tags", "--", remote, "+refs/heads/"+short+":"+target).code != 0 {
		return "", "", false
	}
	sha := gitRead(ctx, w.root, "rev-parse", "--verify", "--end-of-options", target+"^{commit}")
	return sha, target, sha != ""
}

var invalidLaunchPrefix = regexp.MustCompile(`[^A-Za-z0-9_]+`)

func (w launchWorkspace) branchName(settings object) string {
	name := rawString(w.strategy, "branch")
	if name == "" {
		token := uuid.NewString()[:8]
		name = "t3/" + token
		mode, prefix := rawString(settings, "branchNamingMode"), rawString(settings, "branchNamePrefix")
		overrides := asObject(asObject(settings[projectOverrides])[w.project])
		if v, ok := overrides["branchNamingMode"].(string); ok {
			mode = v
		}
		if v, ok := overrides["branchNamePrefix"].(string); ok {
			prefix = v
		}
		if mode == "static" {
			parts := []string{}
			for _, part := range strings.Split(prefix, "/") {
				if clean := strings.Trim(invalidLaunchPrefix.ReplaceAllString(part, "-"), "-"); clean != "" {
					parts = append(parts, clean)
				}
			}
			name = strings.Join(append(parts, token), "/")
		}
	}
	return name
}

func (w launchWorkspace) provision(ctx context.Context) (string, error) {
	if w.strategy["type"] != "worktree" {
		branch := w.strategy["branch"]
		if branch == nil && w.strategy["type"] == "root" {
			if current := gitRead(ctx, w.root, "branch", "--show-current"); current != "" {
				branch = current
			}
		}
		path := rawString(w.strategy, "worktreePath")
		_, err := w.s.dispatch(object{"type": "thread.metadata.update", "threadId": w.thread, "commandId": w.command + ":workspace", "branch": branch, "worktreePath": w.strategy["worktreePath"]})
		if path == "" {
			path = w.root
		}
		return path, err
	}
	p, err := w.plan(ctx)
	if err != nil {
		return "", err
	}
	settings, err := w.s.settings()
	if err != nil {
		return "", err
	}
	name := w.branchName(settings)
	base := rawString(w.strategy, "baseRef")
	r := gitInput{cwd: w.root, newRef: name, name: base, baseRef: base}
	origin := w.strategy["startFromOrigin"] == true
	if p == nil || p.ProjectIsWorktree {
		if origin {
			if sha, ref, ok := w.remoteBase(ctx, base); ok {
				r.name, r.baseRef = sha, ref
			}
		}
		if r.name == base && !taskHasCommit(ctx, w.root, base) && base != "-" && !strings.HasPrefix(base, ":") {
			remote := primaryWorktreeRemote(ctx, w.root)
			if remote != "" && taskHasCommit(ctx, w.root, "refs/remotes/"+remote+"/"+base) {
				r.name = remote + "/" + base
			}
		}
		if temporaryTaskBranch.MatchString(name) {
			if prefix, _, ok := strings.Cut(name, "/"); ok {
				if taskHasCommit(ctx, w.root, "refs/heads/"+prefix) {
					r.newRef = strings.ReplaceAll(name, "/", "-")
				}
			}
		}
	}
	var result object
	if p != nil {
		result, err = w.s.createPlannedWorktree(ctx, p, r, true, settings, origin, base)
	} else {
		common := gitRead(ctx, w.root, "rev-parse", "--path-format=absolute", "--git-common-dir")
		if common == "" {
			return "", errors.New("could not resolve the common Git directory")
		}
		result, err = w.s.createStandaloneWorktree(ctx, r, realOrClean(common), w.project)
	}
	if err != nil {
		return "", err
	}
	tree := asObject(result["worktree"])
	path := rawString(tree, "path")
	_, err = w.s.dispatch(object{"type": "thread.metadata.update", "threadId": w.thread, "commandId": w.command + ":workspace", "branch": tree["refName"], "worktreePath": path})
	if err != nil {
		cleanup := context.WithoutCancel(ctx)
		if p != nil {
			_ = w.s.clearTaskFolder(cleanup, &p.taskCheckout, false, true, true, rawString(tree, "refName"))
		} else {
			_ = removeGitWorktree(cleanup, w.root, path, false)
		}
		return "", err
	}
	return path, nil
}

func (w launchWorkspace) start() {
	w.s.jobs.Add(1)
	go func() {
		defer w.s.jobs.Done()
		if _, err := w.provision(w.s.ctx); err != nil {
			fmt.Fprintln(os.Stderr, "Preparing thread worktree:", taskErrorDetail(err))
		}
	}()
}
