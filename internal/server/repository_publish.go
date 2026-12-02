package server

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"strings"
)

func (s *Server) createGithubRepository(ctx context.Context, name, visibility string) (object, *githubFailure) {
	host := cmp.Or(strings.ToLower(strings.TrimSpace(os.Getenv("GH_HOST"))), "github.com")
	path := "/user/repos"
	var owner string
	if r, ok := githubSelector(name, host); ok {
		host, owner, name = r.host, r.owner, r.name
		viewer, err := s.githubViewerLogin(ctx, host)
		if err != nil {
			return nil, err
		}
		if !strings.EqualFold(viewer, owner) {
			path = "/orgs/" + githubURIComponent(owner) + "/repos"
		}
	}
	token, err := s.githubToken(ctx, host)
	if err != nil {
		return nil, err
	}
	raw, err := s.githubSend(ctx, host, token, path, object{"name": name, "private": visibility == "private"}, githubHTTPOptions{method: "POST", quota: githubQuotaReserve})
	if err != nil {
		if err.detail == githubNoPR {
			return nil, &githubFailure{"No organization named " + cmp.Or(owner, "that") + " that this account can create repositories in.", err.cause}
		}
		return nil, err
	}
	repo, err := decodeGithubRepository(raw)
	if err != nil {
		return nil, err
	}
	return object{"provider": "github", "nameWithOwner": repo["full_name"], "url": repo["html_url"], "sshUrl": repo["ssh_url"]}, nil
}

func (s *Server) publishRepository(ctx context.Context, input object) (object, error) {
	cwd, provider := str(input, "cwd"), str(input, "provider")
	defer func() {
		if common := gitRead(ctx, cwd, "rev-parse", "--path-format=absolute", "--git-common-dir"); common != "" {
			s.branches.slot(common).invalidated.Store(true)
			s.refreshBranch(cwd)
		}
		s.resolveIdentity(ctx, cwd, true)
		s.changedStatus(cwd)
	}()
	failure := func(detail string, cause object) error {
		v := object{"_tag": "SourceControlRepositoryError", "provider": provider, "operation": "publishRepository", "detail": detail}
		if cause != nil {
			v["cause"] = cause
		}
		return &rpcFailure{v}
	}
	if provider == "unknown" {
		return nil, failure("Choose a source control provider before continuing.", nil)
	}
	if provider != "github" {
		return nil, failure("This t3go release supports repository publication on GitHub only.", nil)
	}
	const generic = "The source control operation could not be completed."
	repo, err := s.createGithubRepository(ctx, str(input, "repository"), str(input, "visibility"))
	if err != nil {
		return nil, failure(generic, namedCause("SourceControlProviderError", "Source control provider github failed in createRepository: "+err.detail, err.cause))
	}
	protocol := str(input, "protocol")
	url := str(repo, "sshUrl")
	if protocol == "https" {
		url = str(repo, "url")
	}
	name, problem := ensureRepositoryRemote(ctx, cwd, cmp.Or(str(input, "remoteName"), "origin"), url)
	if problem != nil {
		return nil, failure(generic, gitPullCause(problem))
	}
	branch := gitRead(ctx, cwd, "symbolic-ref", "--quiet", "--short", "HEAD")
	result := object{"repository": repo, "remoteName": name, "remoteUrl": url, "branch": cmp.Or(branch, "main"), "status": "remote_added"}
	if gitRun(ctx, cwd, 0, "rev-parse", "--verify", "HEAD").code != 0 {
		return result, nil
	}
	target := strings.TrimPrefix(branch, name+"/")
	push := func() *rpcFailure {
		if branch == "" {
			return &rpcFailure{object{"operation": "GitVcsDriver.pushCurrentBranch", "cwd": cwd, "detail": "Cannot push from detached HEAD."}}
		}
		out := gitRun(ctx, cwd, 0, "push", "--", name, "HEAD:refs/heads/"+target)
		if out.code != 0 {
			return out.failure("GitVcsDriver.pushCurrentBranch.pushWithRequestedRemote", cwd, "Git command exited with a non-zero status.", 4)
		}
		return recordPushedUpstream(ctx, cwd, branch, name, target)
	}
	problem = push()
	if problem != nil && protocol != "ssh" && url == repo["sshUrl"] {
		reason := str(problem.value, "reason")
		if reason == "authentication_failed" || reason == "host_key_unverified" {
			https := str(repo, "url")
			if branchConfigWrite(ctx, cwd, "remote", "set-url", name, https).code == 0 {
				url = https
				problem = push()
			}
		}
	}
	if problem != nil {
		return nil, failure(publishPushFailure(repo, name, url, str(problem.value, "reason")), gitPullCause(problem))
	}
	result["remoteUrl"], result["status"] = url, "pushed"
	return result, nil
}

func publishPushFailure(repo object, name, url, reason string) string {
	detail := fmt.Sprintf("Created %s and added it as remote %q, but the push failed", repo["nameWithOwner"], name)
	switch reason {
	case "authentication_failed":
		if url == repo["sshUrl"] {
			detail += fmt.Sprintf(" because SSH authentication was rejected. Add an SSH key to your account, or switch the remote to HTTPS with \"git remote set-url %s %s\", then push again.", name, repo["url"])
		} else {
			detail += " because Git could not authenticate. Check your Git credentials, then push again."
		}
	case "host_key_unverified":
		detail += fmt.Sprintf(" because the host's SSH key is not trusted yet. Verify it by connecting once with ssh, or switch the remote to HTTPS with \"git remote set-url %s %s\", then push again.", name, repo["url"])
	default:
		detail += ". Fix the problem, then push again."
	}
	return detail
}
