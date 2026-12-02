package server

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
)

func (s *Server) githubCheckoutRepository(ctx context.Context, r githubRepository) (object, *githubFailure) {
	token, err := s.githubToken(ctx, r.host)
	if err != nil {
		return nil, err
	}
	path := "/repos/" + githubURIComponent(r.owner) + "/" + githubURIComponent(r.name)
	v, err := s.githubRequest(ctx, r.host, token, path, nil)
	if err != nil {
		if err.detail == githubNoPR {
			return nil, &githubFailure{"Repository not found. Check the owner and name and try again.", err.cause}
		}
		if err.detail == "GitHub returned an invalid change request list." {
			return nil, &githubFailure{"GitHub returned an invalid repository.", err.cause}
		}
		return nil, err
	}
	return decodeGithubRepository(v)
}

func decodeGithubRepository(v any) (object, *githubFailure) {
	shape := storageContracts.Roots["GitHubRepository"]
	decoded, ok := decodeStoredShape(shape, v, "")
	if !ok {
		issue := forgeRecordError(shape, v, "")
		return nil, &githubFailure{"GitHub returned an invalid repository.", githubRestDecode(issue).cause}
	}
	return asObject(decoded), nil
}

func githubCheckoutError(err error) *githubFailure {
	const detail = "The pull request could not be checked out with git."
	if e, ok := err.(*rpcFailure); ok {
		return &githubFailure{detail, gitPullCause(e)}
	}
	return &githubFailure{detail, namedCause("Error", err.Error(), nil)}
}

func githubCheckoutRemote(remotes, host, project string) string {
	for line := range strings.SplitSeq(remotes, "\n") {
		m := fetchRemoteLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		if r, ok := githubRemote(m[2]); ok && r.host == host && strings.EqualFold(r.owner+"/"+r.name, project) {
			return m[1]
		}
	}
	return ""
}

func (s *Server) checkoutGithubPull(ctx context.Context, cwd, ref, providerRemote string) *githubFailure {
	// The provider reads the PR again at checkout time; the outer workflow retains its original head.
	pr, fail := s.githubPullRequest(ctx, cwd, ref, providerRemote)
	if fail != nil {
		return fail
	}
	base, _, fail := githubPullLocator(ctx, cwd, ref, providerRemote)
	if fail != nil {
		return fail
	}
	baseProject := base.owner + "/" + base.name
	cross := pr.cross
	if !pr.crossSpecified {
		cross = pr.sourceProject != "" && !strings.EqualFold(pr.sourceProject, baseProject)
	}
	remotes := gitRead(ctx, cwd, "remote", "-v")
	baseRemote := githubCheckoutRemote(remotes, base.host, baseProject)
	if baseRemote == "" {
		baseRemote = primaryWorktreeRemote(ctx, cwd)
	}
	head := str(pr.summary, "headBranch")
	branch := head
	if cross {
		repo, e := s.githubCheckoutRepository(ctx, base)
		if e != nil {
			return e
		}
		if pr.owner != "" && repo["default_branch"] == head {
			branch = pr.owner + "/" + head
		}
	}
	names := gitRun(ctx, cwd, 10*time.Second, "branch", "--list", "--no-column", "--format=%(refname:lstrip=2)")
	if names.code != 0 {
		return githubCheckoutError(names.failure("GitVcsDriver.listLocalBranchNames", cwd, "Git command exited with a non-zero status.", 4))
	}
	exists := slices.Contains(strings.Split(strings.TrimSpace(names.stdout), "\n"), branch)
	remote := baseRemote
	if cross {
		remote = s.githubForkRemote(ctx, cwd, base.host, remotes, pr)
	}
	target := "refs/remotes/" + remote + "/" + head
	tracked := remote != "" && fetchPullTracking(ctx, cwd, remote, head).code == 0
	if !tracked {
		args := []string{"fetch", "--quiet", "--no-tags", "--", baseRemote, fmt.Sprintf("refs/pull/%v/head", pr.summary["number"])}
		if o := gitExec(ctx, cwd, 30*time.Second, gitOptions{limit: 16 << 20, worktreeProcess: true}, args...); o.code != 0 {
			return githubCheckoutError(o.failure("GitHubSourceControlProvider.checkoutPullRequest.fetchPullRef", cwd, "Git command exited with a non-zero status.", len(args)))
		}
		o := gitRun(ctx, cwd, 10*time.Second, "rev-parse", "--verify", "FETCH_HEAD^{commit}")
		if o.code != 0 {
			return githubCheckoutError(o.failure("GitVcsDriver.resolveCommit", cwd, "Git command exited with a non-zero status.", 3))
		}
		target = strings.TrimSpace(o.stdout)
	}
	if !exists {
		if err := createBranchAt(ctx, cwd, branch, target, "GitVcsDriver.createBranch", "git branch create failed"); err != nil {
			return githubCheckoutError(err)
		}
	}
	if _, err := gitCheckout(ctx, gitInput{cwd: cwd, name: branch}); err != nil {
		return githubCheckoutError(err)
	}
	if exists {
		args := []string{"merge", "--ff-only", "--quiet", target}
		if o := gitRun(ctx, cwd, 30*time.Second, args...); o.code != 0 {
			return githubCheckoutError(o.failure("GitHubSourceControlProvider.checkoutPullRequest.sync", cwd, "Git command exited with a non-zero status.", len(args)))
		}
	}
	if tracked {
		if err := setPullTracking(ctx, cwd, remote, head, branch); err != nil {
			return githubCheckoutError(err)
		}
	}
	return nil
}

func (s *Server) githubForkRemote(ctx context.Context, cwd, host, remotes string, pr *forgePull) string {
	if existing := githubCheckoutRemote(remotes, host, pr.sourceProject); existing != "" {
		return existing
	}
	owner, name, ok := strings.Cut(pr.sourceProject, "/")
	if !ok {
		return ""
	}
	repo, err := s.githubCheckoutRepository(ctx, githubRepository{host, owner, name})
	if err != nil {
		return ""
	}
	origins := gitRead(ctx, cwd, "config", "--get-all", "remote.origin.url")
	first, _, _ := strings.Cut(origins, "\n")
	return ensurePullRemote(ctx, cwd, pr.owner, pullCloneURL(first, str(repo, "html_url"), str(repo, "ssh_url")))
}
