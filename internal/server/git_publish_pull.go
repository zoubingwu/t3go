package server

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

type pullPublication struct {
	head                  forgeStatusHead
	upstream, upstreamRef string
	push, track           bool
}

func (c *createPullCheckout) publication(ctx context.Context, usePushTarget bool) pullPublication {
	read := func(args ...string) string { return gitRead(ctx, c.cwd, args...) }
	tracking, upref := forgeStatusUpstream(ctx, c.cwd, c.branch)
	upstream := strings.TrimPrefix(upref, "refs/remotes/"+tracking+"/")
	if tracking == "." {
		upstream = strings.TrimPrefix(upref, "refs/heads/")
	}
	hasUpstream := upref != ""
	if !hasUpstream && tracking != "" && tracking != "." {
		merge := read("config", "--get", "branch."+c.branch+".merge")
		if gone, ok := strings.CutPrefix(merge, "refs/heads/"); ok {
			upstream = gone
			upref = "refs/remotes/" + tracking + "/" + gone
		}
	}
	alias := upstream != "" && (c.branch == upstream || strings.HasSuffix(c.branch, "/"+upstream) && strings.HasSuffix(strings.TrimPrefix(upref, "refs/remotes/"), "/"+c.branch))
	configured := read("config", "--get", "branch."+c.branch+".pushRemote")
	if configured == "" {
		configured = read("config", "--get", "remote.pushDefault")
	}
	remote := configured
	if remote == "" && alias && tracking != "." {
		remote = tracking
	}
	if remote == "" {
		remote = primaryPullRemote(ctx, c.cwd)
	}
	dest := strings.TrimPrefix(c.branch, remote+"/")
	if alias && tracking != "." {
		dest = upstream
	}
	if tracking == "." {
		dest = c.branch
	}
	ahead := 0
	if hasUpstream {
		ahead, _ = strconv.Atoi(read("rev-list", "--count", "--end-of-options", upref+"..HEAD"))
	}
	push := !hasUpstream || ahead > 0 || alias && configured != "" && configured != tracking
	if !push && !usePushTarget {
		remote = tracking
		dest = upstream
	}
	return pullPublication{head: statusHeadContext(ctx, c.cwd, dest, remote, c.repo), upstream: upstream, upstreamRef: upref, push: push, track: !hasUpstream || !alias || tracking == "."}
}

func primaryPullRemote(ctx context.Context, cwd string) string {
	remotes := strings.Fields(gitRead(ctx, cwd, "remote"))
	if slices.Contains(remotes, "origin") {
		return "origin"
	}
	if len(remotes) > 0 {
		return remotes[0]
	}
	return ""
}

var pushRejected = regexp.MustCompile(`(?im)^[ \t]*![ \t]+\[remote rejected\]`)
var pushDiverged = regexp.MustCompile(`(?im)^[ \t]*![ \t]+\[rejected\][^\n]*\((?:non-fast-forward|fetch first)\)`)

func pushFailure(out gitOutput) string {
	detail := "Git command exited with a non-zero status."
	reason := gitTransportFailure(out.stderr)
	switch {
	case reason != "":
	case pushRejected.MatchString(out.stderr):
		detail = "The remote rejected the push. Push this branch from a terminal to see the server's message."
		reason = "push_rejected_by_remote"
	case pushDiverged.MatchString(out.stderr) && strings.Contains(out.stderr, "error: failed to push some refs"):
		detail = "The remote has commits this branch doesn't have. Pull or rebase, then push again."
		reason = "push_rejected_non_fast_forward"
	}
	if reason != "" {
		detail += " (" + reason + ")"
	}
	return detail
}

func (c *createPullCheckout) publish(ctx context.Context, p pullPublication, caller mcpCaller) (bool, object) {
	opts := gitOptions{limit: 1 << 20, worktreeProcess: true}
	skipped := false
	var configs [][2]string
	restricted := (launchWorkspace{s: c.s, thread: caller.thread, asker: caller.thread}).projectCommandRefusal() != ""
	inspect := func() (pullPushHooks, object) {
		hooks, err := readPullPushHooks(ctx, c.cwd)
		if err != nil {
			return hooks, mcpTextError(createGitError("createPullRequest", "Could not read the repository's push hooks. Nothing was pushed.").Error())
		}
		if hooks.digest != "" && hooks.digest != caller.hookDigest {
			if caller.hookAttempts >= 3 {
				return hooks, mcpTextError("This repository's push hooks kept changing while approval was asked. Nothing was pushed.")
			}
			if caller.hookForm {
				return hooks, hooks.request(&c.s.mcpThreads, caller.thread, c.cwd, c.branch, caller.hookAttempts+1)
			}
			skipped = true
		}
		return hooks, nil
	}
	if restricted {
		if _, failure := inspect(); failure != nil {
			return false, failure
		}
	}
	if restricted {
		hooks, failure := inspect()
		if failure != nil {
			return false, failure
		}
		configs = hooks.off
		if !skipped && hooks.digest != "" {
			approved, cleanup, err := hooks.approvedConfig(ctx, c.s.dir)
			if err != nil {
				return false, mcpTextError(createGitError("createPullRequest", fmt.Sprintf("Could not push %s: %s", c.branch, err)).Error())
			}
			defer cleanup()
			configs = approved
		}
	}
	if err := c.pushBranch(ctx, p, configs, opts); err != nil {
		return false, mcpTextError(createGitError("createPullRequest", rawString(err.value, "detail")).Error())
	}
	return skipped, nil
}

func (c *createPullCheckout) pushBranch(ctx context.Context, p pullPublication, configs [][2]string, opts gitOptions) *rpcFailure {
	configKey := "branch." + c.branch + "."
	if p.track && p.upstream != "" && p.upstream != c.branch && gitRead(ctx, c.cwd, "config", "--get", configKey+"t3-merge-base") == "" && gitRead(ctx, c.cwd, "config", "--get", configKey+"gh-merge-base") == "" {
		if out := gitRun(ctx, c.cwd, 0, "config", configKey+"t3-merge-base", p.upstream); out.code != 0 {
			return out.failure("GitVcsDriver.writeConfigValue", c.cwd, pushFailure(out), 3)
		}
		if gitRead(ctx, c.cwd, "config", "--get", configKey+"t3-merge-base-ref") == "" {
			if out := gitRun(ctx, c.cwd, 0, "config", configKey+"t3-merge-base-ref", p.upstreamRef); out.code != 0 {
				return out.failure("GitVcsDriver.writeConfigValue", c.cwd, pushFailure(out), 3)
			}
		}
	}
	var push []string
	for _, setting := range configs {
		push = append(push, "-c", setting[0]+"="+setting[1])
	}
	push = append(push, "push")
	if p.head.remote != "" {
		push = append(push, "--", p.head.remote, "HEAD:refs/heads/"+p.head.branch)
	}
	out := gitExec(ctx, c.cwd, 0, opts, push...)
	if out.code != 0 {
		return out.failure("GitVcsDriver.pushCurrentBranch.pushWithUpstream", c.cwd, fmt.Sprintf("Could not push %s: %s", c.branch, pushFailure(out)), len(push))
	}
	if p.track {
		return recordPushedUpstream(ctx, c.cwd, c.branch, p.head.remote, p.head.branch)
	}
	return nil
}

func recordPushedUpstream(ctx context.Context, cwd, branch, remote, target string) *rpcFailure {
	record := func(key, value string) bool {
		return branchConfigWrite(ctx, cwd, "config", "branch."+branch+"."+key, value).code == 0
	}
	ok := record("merge", "refs/heads/"+target) && record("remote", remote)
	if rebase := gitRead(ctx, cwd, "config", "--get", "branch.autoSetupRebase"); ok && (rebase == "remote" || rebase == "always") {
		ok = record("rebase", "true")
	}
	if !ok {
		return &rpcFailure{object{"_tag": "GitCommandError", "operation": "GitVcsDriver.pushCurrentBranch", "command": "git", "cwd": cwd, "detail": "Pushed " + branch + " to " + remote + "/" + target + ", but could not record it as the branch's upstream. Set the upstream, then try again."}}
	}
	return nil
}
