package server

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

var nonBranchFragment = regexp.MustCompile("[^a-z0-9/_-]+")
var duplicateBranchSlash = regexp.MustCompile("/+")
var duplicateBranchDash = regexp.MustCompile("-+")

func forkBranchName(number, head string, branches map[string]bool) string {
	suffix := strings.ToLower(foldLatin(head))
	suffix = strings.NewReplacer("'", "", "\"", "", "\x60", "").Replace(suffix)
	suffix = nonBranchFragment.ReplaceAllString(suffix, "-")
	suffix = duplicateBranchSlash.ReplaceAllString(suffix, "/")
	suffix = strings.Trim(duplicateBranchDash.ReplaceAllString(suffix, "-"), "_/-")
	suffix = strings.TrimRight(suffix[:min(len(suffix), 64)], "_/-")
	if suffix == "" {
		suffix = "update"
	}
	free := func(name string) bool {
		for branch := range branches {
			if strings.HasPrefix(branch, name+"/") || strings.HasPrefix(name, branch+"/") {
				return false
			}
		}
		return true
	}
	if name := "t3code/pr-" + number + "/" + suffix; free(name) {
		return name
	}
	base := "t3code-pr-" + number + "-" + strings.ReplaceAll(suffix, "/", "-")
	for i, name := 2, base; ; i++ {
		if free(name) {
			return name
		}
		name = base + "-" + strconv.Itoa(i)
	}
}

func hostedPullRef(kind, number string) string {
	if kind == "github" {
		return "refs/pull/" + number + "/head"
	}
	return "refs/merge-requests/" + number + "/head"
}

func (s *Server) preparePullWorktree(ctx context.Context, cwd, kind, thread string, pr *forgePull) (object, error) {
	head := str(pr.summary, "headBranch")
	number := fmt.Sprint(pr.summary["number"])
	branch := head
	branches := map[string]bool{}
	if pr.cross {
		args := []string{"for-each-ref", "--format=%(refname:lstrip=2)", "refs/heads"}
		o := gitRun(ctx, cwd, 5*time.Second, args...)
		if o.code != 0 {
			return nil, o.failure("GitManager.preparePullRequestThread.localBranches", cwd, "git command failed", len(args))
		}
		for name := range strings.SplitSeq(o.stdout, "\n") {
			if name != "" {
				branches[name] = true
			}
		}
		branch = forkBranchName(number, head, branches)
	}
	common := gitRead(ctx, cwd, "rev-parse", "--path-format=absolute", "--git-common-dir")
	existing := gitRun(ctx, cwd, 5*time.Second, "show-ref", "--verify", "--quiet", "refs/heads/"+branch).code == 0
	checked := func() (string, bool) {
		paths := gitWorktrees(ctx, cwd, common)
		if path := paths[branch]; path != "" {
			return path, true
		}
		if branch != head && !existing && paths[head] != "" && realOrClean(paths[head]) != realOrClean(cwd) {
			return paths[head], false
		}
		return "", false
	}
	path, exact := checked()
	remoteRef := hostedPullRef(kind, number)
	if path == "" && !existing {
		if err := s.materializePullBranch(ctx, cwd, kind, branch, remoteRef, pr); err != nil {
			return nil, err
		}
		path, exact = checked()
	}
	if path != "" && realOrClean(path) == realOrClean(cwd) {
		return nil, &rpcFailure{object{"_tag": "GitManagerError", "operation": "preparePullRequestThread", "cwd": cwd, "detail": "This PR branch is already checked out in the main repo. Use Local, or switch the main repo off that branch before creating a worktree thread."}}
	}
	var onTarget, setup bool
	switch {
	case path == "":
		var claimed func(string)
		if existing {
			claimed = func(dir string) { onTarget = s.refreshPullWorktree(ctx, dir, kind, branch, remoteRef, pr, true) }
		}
		var project string
		_ = s.db.QueryRowContext(ctx, "SELECT project_id FROM projection_projects WHERE workspace_root=? AND deleted_at IS NULL LIMIT 1", cwd).Scan(&project)
		result, err := s.claimStandaloneWorktree(ctx, gitInput{cwd: cwd, name: branch}, realOrClean(common), project, claimed)
		if err != nil {
			return nil, err
		}
		path = str(asObject(result["worktree"]), "path")
		if !existing {
			s.configurePullUpstream(ctx, path, branch, kind, pr)
			onTarget = true
		}
		setup = true
	case exact:
		before := gitRead(ctx, path, "rev-parse", "--verify", "HEAD^{commit}")
		onTarget = s.refreshPullWorktree(ctx, path, kind, branch, remoteRef, pr, false)
		setup = onTarget && before != gitRead(ctx, path, "rev-parse", "--verify", "HEAD^{commit}")
	}
	if setup && thread != "" {
		s.startPullSetup(ctx, thread, cwd, path)
	}
	return object{"pullRequest": pr.summary, "branch": branch, "worktreePath": path, "isOnPullRequestHead": onTarget}, nil
}

func (s *Server) refreshPullWorktree(ctx context.Context, path, kind, branch, remoteRef string, pr *forgePull, newCheckout bool) bool {
	previous := gitRead(ctx, path, "rev-parse", "--verify", "@{upstream}^{commit}")
	s.configurePullUpstream(ctx, path, branch, kind, pr)
	target := ""
	remote := primaryWorktreeRemote(ctx, path)
	if gitExec(ctx, path, 5*time.Minute, gitOptions{limit: 1 << 20, worktreeProcess: true}, "fetch", "--quiet", "--no-tags", "--", remote, remoteRef).code == 0 {
		target = gitRead(ctx, path, "rev-parse", "--verify", "FETCH_HEAD^{commit}")
	}
	if target == "" || newCheckout && pr.sha != "" && pr.sha != target {
		upstream := gitRead(ctx, path, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{upstream}")
		if !newCheckout && !strings.HasSuffix(upstream, "/"+str(pr.summary, "headBranch")) {
			return false
		}
		target = gitRead(ctx, path, "rev-parse", "--verify", "@{upstream}^{commit}")
		if newCheckout && target != pr.sha {
			return false
		}
	}
	if newCheckout && target != "" {
		head := gitRead(ctx, path, "rev-parse", "--verify", "HEAD^{commit}")
		if gitRead(ctx, path, "for-each-ref", "--contains", head, "refs/remotes") != "" || slices.Contains(strings.Split(gitRead(ctx, path, "log", "--walk-reflogs", "--format=%H", "@{upstream}"), "\n"), head) {
			previous = head
		}
	}
	return refreshPullCommit(ctx, path, target, previous)
}

func (s *Server) materializePullBranch(ctx context.Context, cwd, kind, branch, remoteRef string, pr *forgePull) error {
	primary := primaryWorktreeRemote(ctx, cwd)
	fetchRef := func() *rpcFailure {
		args := []string{"fetch", "--quiet", "--no-tags", "--", primary, "+" + remoteRef + ":refs/heads/" + branch}
		o := gitExec(ctx, cwd, 5*time.Minute, gitOptions{limit: 1 << 20, worktreeProcess: true}, args...)
		if o.code == 0 {
			return nil
		}
		return o.failure("GitVcsDriver.fetchRefIntoBranch", cwd, "git fetch ref into branch failed", len(args))
	}
	head := str(pr.summary, "headBranch")
	var cause object
	source := pr.sourceProject != ""
	remote := ""
	if source {
		remote, cause = s.pullSourceRemote(ctx, cwd, kind, pr)
	} else {
		f := fetchRef()
		if f == nil {
			return nil
		}
		cause = gitPullCause(f)
		if !pr.cross && pr.summary["state"] == "open" && samePullRepository(ctx, cwd, primary, kind, str(pr.summary, "url")) {
			remote = primary
		}
	}
	if remote != "" {
		o := fetchPullTracking(ctx, cwd, remote, head)
		if o.code == 0 {
			var err error
			ref := remote + "/" + head
			if gitRun(ctx, cwd, 5*time.Second, "show-ref", "--verify", "--quiet", "refs/heads/"+branch).code != 0 {
				err = createBranchAt(ctx, cwd, branch, ref, "GitVcsDriver.fetchRemoteBranch.materialize", "git branch create failed")
			} else if out := branchConfigWrite(ctx, cwd, "branch", "--force", "--", branch, ref); out.code != 0 {
				err = out.failure("GitVcsDriver.fetchRemoteBranch.materialize", cwd, "Git command exited with a non-zero status.", 5)
			}
			if err == nil && source {
				err = setPullTracking(ctx, cwd, remote, head, branch)
			}
			if err == nil {
				return nil
			}
			if f, ok := err.(*rpcFailure); ok {
				cause = gitPullCause(f)
			}
		} else {
			cause = gitPullCause(o.failure("GitVcsDriver.fetchRemoteBranch.fetch", cwd, "Git command exited with a non-zero status.", 6))
		}
	}
	if fetchRef() == nil {
		return nil
	}
	var repo any
	if source {
		repo = pr.sourceProject
	}
	number := pr.summary["number"]
	return &rpcFailure{object{"_tag": "GitPullRequestMaterializationError", "cwd": cwd, "pullRequestNumber": number, "headRepository": repo, "headBranch": head, "localBranch": branch, "cause": namedCause("AggregateError", fmt.Sprintf("Repository-head and pull-request-ref fetches both failed for pull request #%v.", number), cause)}}
}

func gitPullCause(f *rpcFailure) object {
	v := f.value
	message := fmt.Sprintf("Git command failed in %s (%s): %s", v["operation"], v["cwd"], v["detail"])
	if reason := str(v, "reason"); reason != "" {
		message += " (" + reason + ")"
	}
	return namedCause("GitCommandError", message, nil)
}

func samePullRepository(ctx context.Context, cwd, remote, kind, raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	segment := "/pull/"
	if kind == "gitlab" {
		segment = "/-/merge_requests/"
	}
	path, _, ok := strings.Cut(u.EscapedPath(), segment)
	if !ok {
		return false
	}
	return pullRemoteKey(u.Scheme+"://"+u.Host+path) == pullRemoteKey(gitRead(ctx, cwd, "config", "--get", "remote."+remote+".url"))
}
