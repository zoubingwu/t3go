package server

import (
	"context"
	"fmt"
	"maps"
	"net/url"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

const childPRReport = "End your reply with: PR <full URL>, head <SHA>, checks and reviews <state>."

type createPullCheckout struct {
	s                  *Server
	cwd, branch, token string
	repo               githubRepository
}

func createGitError(op, detail string) error {
	return fmt.Errorf("Git manager failed in %s: %s", op, detail)
}
func createHostError(op string, f *githubFailure) error {
	return fmt.Errorf("Source control provider github failed in %s: %s", op, f.detail)
}

func (c *createPullCheckout) repoPath() string {
	return "/repos/" + githubURIComponent(c.repo.owner) + "/" + githubURIComponent(c.repo.name)
}

func (c *createPullCheckout) open(ctx context.Context, head forgeStatusHead) (*forgePull, error) {
	token, f := c.s.githubToken(ctx, c.repo.host)
	if f != nil {
		return nil, createHostError("listChangeRequests", f)
	}
	c.token = token
	list, f := c.s.githubListPRs(ctx, c.repo, token, head.branch, "open", 100, false)
	if f != nil {
		return nil, createHostError("listChangeRequests", f)
	}
	for _, pr := range list {
		if head.matches(pr) {
			return pr, nil
		}
	}
	return nil, nil
}

func (c *createPullCheckout) base(ctx context.Context, head forgeStatusHead, upstream string) string {
	key := "branch." + c.branch + "."
	read := func(k string) string { return gitRead(ctx, c.cwd, "config", "--get", key+k) }
	configured := read("t3-merge-base-ref")
	if !(strings.HasPrefix(configured, "refs/heads/") || strings.HasPrefix(configured, "refs/remotes/")) || gitRead(ctx, c.cwd, "rev-parse", "--verify", "--quiet", "--end-of-options", configured+"^{commit}") == "" {
		configured = read("t3-merge-base")
		if configured == "" {
			configured = read("gh-merge-base")
		}
	}
	if configured != "" {
		ref := ""
		if !strings.HasPrefix(configured, "refs/") {
			ref = comparisonRef(ctx, c.cwd, "refs/heads/"+configured)
		}
		if ref == "" {
			ref = comparisonRef(ctx, c.cwd, configured)
		}
		if ref != "" {
			if branch, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
				return branch
			}
			if remote, ok := strings.CutPrefix(ref, "refs/remotes/"); ok {
				if _, branch, ok := strings.Cut(remote, "/"); ok {
					return branch
				}
			}
		}
	}
	if !head.cross && upstream != "" && upstream != c.branch {
		return upstream
	}
	token, f := c.s.githubToken(ctx, c.repo.host)
	if f == nil {
		v, f := c.s.githubRequest(ctx, c.repo.host, token, c.repoPath(), nil)
		if branch := str(asObject(v), "default_branch"); f == nil && branch != "" {
			return branch
		}
	}
	if branch := statusDefaultBranch(ctx, c.cwd, primaryPullRemote(ctx, c.cwd)); branch != "" {
		return branch
	}
	return "main"
}

func (c *createPullCheckout) create(ctx context.Context, args object, head forgeStatusHead, upstream string) (*forgePull, bool, error) {
	pr, err := c.open(ctx, head)
	if err != nil || pr != nil {
		return pr, false, err
	}
	base := c.base(ctx, head, upstream)
	if explicit := strings.Trim(rawString(args, "base"), jsWhitespace); explicit != "" {
		base = explicit
	}
	selector := head.branch
	if head.cross && head.owner != "" {
		selector = head.owner + ":" + head.branch
	}
	data := object{"base": base, "head": selector, "title": strings.Trim(rawString(args, "title"), jsWhitespace), "body": args["body"], "maintainer_can_modify": true}
	if args["draft"] == true {
		data["draft"] = true
	}
	_, f := c.s.githubSend(ctx, c.repo.host, c.token, c.repoPath()+"/pulls", data, githubHTTPOptions{method: "POST", quota: githubQuotaReserve})
	if f != nil {
		return nil, false, createHostError("createChangeRequest", f)
	}
	pr, _ = c.open(ctx, head)
	return pr, true, nil
}

func (s *Server) mcpCreatePull(ctx context.Context, caller mcpCaller, thread, args object) object {
	project, err := projectFrom(s.exportReaders, rawString(thread, "projectId"))
	if err != nil || project == nil || project["deletedAt"] != nil {
		return mcpTextError("No project in this environment is a checkout of , so its pull requests cannot be read here. Add one with t3_project_create.")
	}
	cwd := rawString(thread, "worktreePath")
	if cwd == "" {
		cwd = rawString(project, "workspaceRoot")
	}
	if caller.hookReply != "" && (launchWorkspace{s: s, thread: caller.thread, asker: caller.thread}).projectCommandRefusal() != "" {
		record, approved := s.mcpThreads.takeHook(caller.thread, caller.hookState)
		if caller.hookReply != "accept" {
			return mcpTextError(mcpPushHooksDeclined)
		}
		if !approved {
			return mcpTextError(mcpPushHooksUnconfirmed)
		}
		digest, count, _ := strings.Cut(record.state, " ")
		caller.hookDigest = digest
		caller.hookAttempts, _ = strconv.Atoi(count)
	}
	forge, err := s.pullRequestForge(ctx, cwd)
	if err != nil || forge.kind != "github" {
		return mcpTextError("Could not read this thread's project.")
	}
	if args["private"] == true {
		return mcpTextError(createGitError("createPullRequest", "GitHub has no private pull requests. Nothing was pushed. Leave out private to open a public one.").Error())
	}
	branch := gitRead(ctx, cwd, "symbolic-ref", "--quiet", "--short", "HEAD")
	if branch == "" {
		return mcpTextError(createGitError("runPrStep", "Cannot create a pull request from detached HEAD.").Error())
	}
	repo, f := githubRepoForCheckout(ctx, cwd, forge.remote)
	if f != nil {
		return mcpTextError(createHostError("resolveRepository", f).Error())
	}
	repo.owner, repo.name = strings.ToLower(repo.owner), strings.ToLower(repo.name)
	c := createPullCheckout{s: s, cwd: cwd, branch: branch, repo: repo}
	pub := c.publication(ctx)
	skipped := false
	if pub.push {
		if !pub.head.cross && c.base(ctx, pub.head, pub.upstream) == pub.head.branch {
			pr, err := c.open(ctx, pub.head)
			if err != nil {
				return mcpTextError(err.Error())
			}
			if pr == nil {
				return mcpTextError(createGitError("runStackedAction", pub.head.branch+" is the base branch. Check out a feature branch to create a PR.").Error())
			}
		}
		var failure object
		skipped, failure = c.publish(ctx, pub, caller)
		if failure != nil {
			return failure
		}
		defer s.changedStatus(cwd)
	}
	pr, created, err := c.create(ctx, args, pub.head, pub.upstream)
	if err != nil {
		return mcpTextError(err.Error())
	}
	if created && !pub.push {
		defer s.changedStatus(cwd)
	}
	if pr == nil {
		return mcpTextError("The host accepted the PR but does not list it yet. Find it with pull_request_list.")
	}
	rawURL := rawString(pr.summary, "url")
	u, err := url.Parse(rawURL)
	const invalidURL = "This is not a recognised pull request URL. Pass repository and number instead."
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return mcpTextError(invalidURL)
	}
	match := githubPullPath.FindStringSubmatch(u.EscapedPath())
	if match == nil {
		return mcpTextError(invalidURL)
	}
	number, err := strconv.ParseUint(match[3], 10, 53)
	if err != nil {
		return mcpTextError(invalidURL)
	}
	key := pullKey(u.Hostname(), match[1]+"/"+match[2], float64(number))
	result := object{"host": key.host, "repository": key.repository, "number": key.number, "url": rawURL, "created": created}
	if args["draft"] == true && !created {
		ref := object{"host": key.host, "repository": key.repository, "number": key.number, "projectId": project["id"], "allowStale": false}
		summary, err := s.pullSummary(ctx, ref)
		if err == nil && summary["isDraft"] != true {
			ref["action"] = "draft"
			_, err = s.mutatePullDiscussion(ctx, "runAction", ref)
		}
		if err != nil {
			return mcpTextError(createGitError("createPullRequest", "Opened the pull request, but could not make it a draft: "+mcpPullErrorMessage(err)).Error())
		}
	}
	links := storedPullLinks(thread)
	if index := pullLinkIndex(links, key); index < 0 || !visiblePullLink(links[index]) {
		cmd := maps.Clone(result)
		delete(cmd, "created")
		cmd["type"], cmd["threadId"], cmd["source"] = "thread.pull-request.link", caller.thread, "created"
		cmd["commandId"] = "mcp-pr-create:" + caller.thread + ":" + uuid.NewString()
		if _, err := s.changeThreadSidebar(cmd); err != nil {
			return mcpTextError("Could not link the pull request to the thread.")
		}
	}
	if skipped {
		result["note"] = mcpPushHooksSkipped
	}
	if asObject(thread["lineage"])["relationshipToParent"] == "subagent" {
		result["next"] = childPRReport
	}
	return mcpToolResult(orderedIdentityJSON(result, "host", "repository", "number", "url", "created", "note", "next"))
}
