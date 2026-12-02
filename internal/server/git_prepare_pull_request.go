package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var pullCommit = regexp.MustCompile(`^[a-fA-F0-9]{7,64}$`)
var remoteNameChars = regexp.MustCompile(`[^A-Za-z0-9._-]+`)
var trackingNotBranch = regexp.MustCompile(`(?m)^fatal: cannot set up tracking information; starting point '.+' is not a branch$`)

func gitLabProviderError(cwd, ref, operation string, f *gitLabFailure) error {
	return &rpcFailure{object{"_tag": "SourceControlProviderError", "provider": "gitlab", "operation": operation, "cwd": cwd,
		"reference": safeForgeReference(ref), "command": "glab", "detail": f.detail, "cause": f.cause}}
}

func (s *Server) preparePullRequestThread(ctx context.Context, input object) (object, error) {
	const workflow = "GitWorkflowService.preparePullRequestThread"
	cwd := rawString(input, "cwd")
	root := gitRead(ctx, cwd, "rev-parse", "--show-toplevel")
	local := input["mode"] == "local"
	if local {
		if err := s.checkIdleCheckout(ctx, workflow, cwd, root); err != nil {
			return nil, err
		}
	}
	if root == "" {
		return nil, gitWorkflowRouteError(workflow, cwd)
	}
	if local {
		release, err := s.worktreeLeases.acquire(ctx, reservationPath(root))
		if err != nil {
			return nil, err
		}
		defer release()
	}
	ref := numberedPullRequest.ReplaceAllString(rawString(input, "reference"), "$1")
	forge, err := s.supportedPullForge(ctx, cwd, ref)
	if err != nil {
		return nil, err
	}
	refreshStatus := false
	defer func() {
		s.changedStatus(cwd)
		if refreshStatus {
			s.jobs.Go(func() { _, _ = s.gitStatusCall(s.ctx, gitInput{cwd: cwd}, false) })
		}
	}()
	pr, err := s.readForgePull(ctx, cwd, ref, forge)
	if err != nil {
		return nil, err
	}
	if !local {
		result, err := s.preparePullWorktree(ctx, cwd, forge.kind, rawString(input, "threadId"), pr)
		if err == nil {
			s.markCheckedOutPull(ctx, cwd, str(result, "branch"), pr)
			refreshStatus = true
		}
		return result, err
	}
	o := gitRun(ctx, cwd, 10*time.Second, "status", "--porcelain", "--untracked-files=no")
	if o.code != 0 {
		return nil, o.failure("GitManager.preparePullRequestThread.trackedChanges", cwd, "git command failed", 3)
	}
	if strings.TrimSpace(o.stdout) != "" {
		return nil, &rpcFailure{object{"_tag": "GitManagerError", "operation": "preparePullRequestThread", "cwd": cwd,
			"detail": fmt.Sprintf("This repository has uncommitted changes. Commit or stash them before checking out pull request #%v here, or check it out in its own folder.", pr.summary["number"])}}
	}
	if forge.kind == "github" {
		if failure := s.checkoutGithubPull(ctx, cwd, ref, forge.remote); failure != nil {
			return nil, githubProviderError(cwd, ref, "checkoutChangeRequest", failure)
		}
	} else if _, failure := runGlab(ctx, cwd, ref, "mr", "checkout", "--", ref); failure != nil {
		return nil, gitLabProviderError(cwd, ref, "checkoutChangeRequest", failure)
	}
	branch := reviewHead(ctx, cwd)
	if branch == "" {
		branch = rawString(pr.summary, "headBranch")
	}
	s.configurePullUpstream(ctx, cwd, branch, forge.kind, pr)
	onHead := advanceToPullHead(ctx, cwd, pr.sha)
	s.markCheckedOutPull(ctx, cwd, branch, pr)
	refreshStatus = true
	return object{"pullRequest": pr.summary, "branch": branch, "worktreePath": nil, "isOnPullRequestHead": onHead}, nil
}

func (s *Server) markCheckedOutPull(ctx context.Context, cwd, branch string, pr *forgePull) {
	branchConfigWrite(ctx, cwd, "config", "--local", "branch."+branch+".t3-pull-request", rawString(pr.summary, "url"))
	common := gitRead(ctx, cwd, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if common != "" {
		s.branches.slot(common).invalidated.Store(true)
	}
	s.refreshBranch(cwd)
}

// Local checkout only fast-forwards; a divergent branch or a dirty tree stays at its checked-out commit.
func advanceToPullHead(ctx context.Context, cwd, sha string) bool {
	if !pullCommit.MatchString(sha) {
		return false
	}
	target := gitRead(ctx, cwd, "rev-parse", "--verify", sha+"^{commit}")
	if target == "" {
		return false
	}
	return refreshPullCommit(ctx, cwd, target, "")
}

func refreshPullCommit(ctx context.Context, cwd, target, previousUpstream string) bool {
	if target == "" {
		return false
	}
	head := gitRead(ctx, cwd, "rev-parse", "--verify", "HEAD^{commit}")
	if head == target {
		return true
	}
	status := gitRun(ctx, cwd, 10*time.Second, "status", "--porcelain")
	if head == "" || status.code != 0 || strings.TrimSpace(status.stdout) != "" {
		return false
	}
	if gitRun(ctx, cwd, 10*time.Second, "merge-base", "--is-ancestor", head, target).code == 0 {
		return gitRun(ctx, cwd, 0, "merge", "--ff-only", target).code == 0
	}
	if head != previousUpstream || gitRun(ctx, cwd, 10*time.Second, "update-ref", "refs/t3code/pre-refresh", head).code != 0 {
		return false
	}
	return gitRun(ctx, cwd, 0, "reset", "--merge", target).code == 0
}

func (s *Server) configurePullUpstream(ctx context.Context, cwd, branch, kind string, pr *forgePull) {
	remote, _ := s.pullSourceRemote(ctx, cwd, kind, pr)
	if remote == "" {
		return
	}
	head := rawString(pr.summary, "headBranch")
	if fetchPullTracking(ctx, cwd, remote, head).code == 0 {
		setPullTracking(ctx, cwd, remote, head, branch)
	}
}

func (s *Server) pullSourceRemote(ctx context.Context, cwd, kind string, pr *forgePull) (string, object) {
	if pr.sourceProject == "" {
		if !pr.cross {
			return primaryWorktreeRemote(ctx, cwd), nil
		}
		return "", nil
	}
	failure := func(detail string, cause object) (string, object) {
		return "", namedCause("SourceControlProviderError", "Source control provider "+kind+" failed in getRepositoryCloneUrls: "+detail, cause)
	}
	origin := gitRead(ctx, cwd, "config", "--get", "remote.origin.url")
	var clone, owner string
	if kind == "github" {
		u, err := url.Parse(str(pr.summary, "url"))
		if err != nil {
			return failure("Invalid repository.", nil)
		}
		r, ok := githubSelector(pr.sourceProject, u.Host)
		if !ok {
			return failure("Invalid repository.", nil)
		}
		repo, e := s.githubRepositoryCloneInfo(ctx, r)
		if e != nil {
			return failure(e.detail, e.cause)
		}
		clone, owner = pullCloneURL(origin, str(repo, "html_url"), str(repo, "ssh_url")), pr.owner
	} else {
		raw, e := runGlab(ctx, cwd, "", "api", "projects/"+githubURIComponent(pr.sourceProject))
		if e != nil {
			return failure(e.detail, e.cause)
		}
		var v any
		message := ""
		shape := storageContracts.Roots["GitLabRepository"]
		var urls object
		if json.Unmarshal([]byte(raw), &v) != nil {
			message = "Expected a valid JSON string"
		} else if decoded, ok := decodeStoredShape(shape, v, ""); ok {
			urls = asObject(decoded)
		} else {
			message = forgeRecordError(shape, v, "")
		}
		if message != "" {
			const detail = "GitLab CLI returned invalid repository JSON."
			e := gitLabError("GitLabRepositoryDecodeError", "getRepositoryCloneUrls", detail, namedCause("SchemaError", message, nil))
			return failure(detail, e.cause)
		}
		clone = pullCloneURL(origin, str(urls, "web_url"), str(urls, "ssh_url_to_repo"))
		owner, _, _ = strings.Cut(pr.sourceProject, "/")
	}
	return ensurePullRemote(ctx, cwd, owner, clone), nil
}

func pullCloneURL(origin, web, ssh string) string {
	origin = strings.TrimSpace(origin)
	if strings.HasPrefix(strings.ToLower(origin), "ssh://") || scpGitHost.MatchString(origin) || userlessGitHost.MatchString(origin) {
		return ssh
	}
	return web
}

func fetchPullTracking(ctx context.Context, cwd, remote, head string) gitOutput {
	tracking := "refs/remotes/" + remote + "/" + head
	return gitExec(ctx, cwd, 5*time.Minute, gitOptions{limit: 1 << 20, worktreeProcess: true}, "fetch", "--quiet", "--no-tags", "--", remote, "+refs/heads/"+head+":"+tracking)
}
func setPullTracking(ctx context.Context, cwd, remote, head, branch string) error {
	tracking := "refs/remotes/" + remote + "/" + head
	args := []string{"branch", "--set-upstream-to", tracking, "--", branch}
	o := gitRun(ctx, cwd, 10*time.Second, args...)
	if o.code == 0 {
		return nil
	}
	if trackingNotBranch.MatchString(o.stderr) {
		branchConfigWrite(ctx, cwd, "config", "--add", "remote."+remote+".fetch", "+refs/heads/"+head+"*:"+tracking+"*")
	}
	if o = branchConfigWrite(ctx, cwd, args...); o.code != 0 {
		return o.failure("GitVcsDriver.setBranchUpstream", cwd, "Git command exited with a non-zero status.", len(args))
	}
	return nil
}

func pullRemoteKey(raw string) string {
	host, scheme := gitRemoteHost(raw)
	path := raw
	if scheme != "" {
		u, e := url.Parse(raw)
		if e != nil {
			return ""
		}
		path = u.EscapedPath()
		host = u.Hostname()
	} else if host != "" {
		_, path, _ = strings.Cut(raw, ":")
	}
	path = strings.TrimSuffix(strings.Trim(strings.ToLower(path), "/"), ".git")
	parts := strings.FieldsFunc(path, func(r rune) bool { return r == '/' })
	for i, s := range parts {
		parts[i] = githubCanonicalSegment(s)
	}
	host = strings.ToLower(host)
	if host == "altssh.gitlab.com" {
		host = "gitlab.com"
	}
	return host + "/" + strings.Join(parts, "/")
}
func ensurePullRemote(ctx context.Context, cwd, owner, clone string) string {
	host, scheme := gitRemoteHost(clone)
	if host == "" || (scheme != "" && scheme != "http" && scheme != "https" && scheme != "ssh") {
		return ""
	}
	name, _ := ensureRepositoryRemote(ctx, cwd, owner, clone)
	return name
}

func ensureRepositoryRemote(ctx context.Context, cwd, owner, clone string) (string, *rpcFailure) {
	target := pullRemoteKey(clone)
	names := map[string]bool{}
	match := func() (string, *rpcFailure) {
		out := gitRun(ctx, cwd, 0, "remote", "-v")
		if out.code != 0 {
			return "", out.failure("GitVcsDriver.ensureRemote.listRemoteUrls", cwd, "Git command exited with a non-zero status.", 2)
		}
		for line := range strings.SplitSeq(out.stdout, "\n") {
			m := fetchRemoteLine.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			names[m[1]] = true
			if pullRemoteKey(m[2]) == target {
				return m[1], nil
			}
		}
		return "", nil
	}
	if existing, err := match(); existing != "" || err != nil {
		return existing, err
	}
	base := strings.Trim(remoteNameChars.ReplaceAllString(strings.TrimSpace(owner), "-"), "-")
	if base == "" {
		base = "fork"
	}
	name := base
	for n := 1; names[name]; n++ {
		name = base + "-" + strconv.Itoa(n)
	}
	out := branchConfigWrite(ctx, cwd, "remote", "add", "--", name, clone)
	if out.code == 0 {
		return name, nil
	}
	if existing, _ := match(); existing != "" {
		return existing, nil
	}
	return "", out.failure("GitVcsDriver.ensureRemote.add", cwd, "Git command exited with a non-zero status.", 5)
}
