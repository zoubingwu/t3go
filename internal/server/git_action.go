package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
)

type gitAction struct {
	*createPullCheckout
	input         object
	action, phase string
	emit          func(object)
}

func (c *socket) streamGitAction(ctx context.Context, f rpcFrame) {
	if !c.allowed(f.ID, "source-control:write") {
		return
	}
	input := f.Payload
	action, cwd := str(input, "action"), str(input, "cwd")
	if input["threadId"] != nil && (action == "commit_push_pr" || action == "create_pr") && !c.allowed(f.ID, "orchestration:read") {
		return
	}
	root := gitRead(ctx, cwd, "rev-parse", "--show-toplevel")
	if root == "" {
		c.failError(f.ID, gitWorkflowRouteError("GitWorkflowService.runStackedAction", cwd))
		return
	}
	release, err := c.gitActions.acquire(ctx, realOrClean(root))
	if err != nil {
		return
	}
	defer release()
	a := gitAction{createPullCheckout: &createPullCheckout{s: c.Server, cwd: cwd, branch: reviewHead(ctx, cwd)}, action: action, input: input, emit: func(event object) {
		event["action"], event["actionId"], event["cwd"] = action, input["actionId"], cwd
		_ = c.write(object{"_tag": "Chunk", "requestId": f.ID, "values": []object{event}})
	}}
	common := gitRead(ctx, cwd, "rev-parse", "--path-format=absolute", "--git-common-dir")
	defer c.changedStatus(cwd)
	if common != "" {
		defer c.branches.slot(common).invalidated.Store(true)
	}
	result, err := a.run(ctx)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		a.emit(object{"kind": "action_failed", "phase": reviewNull(a.phase), "message": gitActionErrorMessage(err)})
		c.failError(f.ID, err)
		return
	}
	a.emit(object{"kind": "action_finished", "result": result})
	if id := str(input, "threadId"); id != "" {
		if target, ok := parseLinkedPullURL(str(asObject(result["pr"]), "url")); ok {
			_ = c.changeMcpPullLink(target, id, "created", nil)
		}
	}
	if asObject(result["push"])["status"] == "pushed" {
		if project := a.projectID(ctx); project != "" {
			c.refreshPullProject(project)
		}
	}
	c.writeExit(f.ID, object{"_tag": "Success"})
}

func (a *gitAction) projectID(ctx context.Context) string {
	if thread := str(a.input, "threadId"); thread != "" {
		record, _ := threadRow(a.s.exportReaders, thread)
		if id := str(record, "projectId"); id != "" {
			return id
		}
	}
	if id := str(a.input, "projectId"); id != "" {
		return id
	}
	var id string
	_ = a.s.exportReaders.QueryRowContext(ctx, "SELECT project_id FROM projection_projects WHERE deleted_at IS NULL AND workspace_root=? ORDER BY created_at,project_id LIMIT 1", a.cwd).Scan(&id)
	return id
}

func gitActionErrorMessage(err error) string {
	var rpc *rpcFailure
	if !errors.As(err, &rpc) {
		return err.Error()
	}
	v := rpc.value
	op, detail := str(v, "operation"), str(v, "detail")
	switch v["_tag"] {
	case "GitManagerError":
		return createGitError(op, detail).Error()
	case "GitCommandError":
		reason := ""
		if s := str(v, "reason"); s != "" {
			reason = " (" + s + ")"
		}
		return fmt.Sprintf("Git command failed in %s (%s): %s%s", op, v["cwd"], detail, reason)
	case "TextGenerationError":
		return "Text generation failed in " + op + ": " + detail
	case "SourceControlProviderError":
		return fmt.Sprintf("Source control provider %s failed in %s: %s", v["provider"], op, detail)
	}
	return cmp.Or(detail, err.Error())
}

func (a *gitAction) managerError(op, detail string) error {
	return &rpcFailure{object{"_tag": "GitManagerError", "operation": op, "cwd": a.cwd, "detail": detail}}
}

func (a *gitAction) start(phase, label string) {
	a.phase = phase
	a.emit(object{"kind": "phase_started", "phase": phase, "label": label})
}

func (a *gitAction) run(ctx context.Context) (object, error) {
	commit := strings.HasPrefix(a.action, "commit")
	pr := a.action == "create_pr" || a.action == "commit_push_pr"
	feature := a.input["featureBranch"] == true
	if feature && !commit {
		return nil, a.managerError("runStackedAction", "Feature-branch checkout is only supported for commit actions.")
	}
	forge, err := a.s.pullRequestForge(ctx, a.cwd)
	if err != nil {
		return nil, err
	}
	if forge.kind == "github" {
		repo, failure := githubRepoForCheckout(ctx, a.cwd, forge.remote)
		if failure != nil && pr {
			return nil, githubProviderError(a.cwd, "", "resolveRepository", failure)
		}
		a.repo = repo
	}
	pub := a.publication(ctx, true)
	push := strings.Contains(a.action, "push") || pr && pub.push
	var phases []string
	if feature {
		phases = append(phases, "branch")
	}
	if commit {
		phases = append(phases, "commit")
	}
	if push {
		phases = append(phases, "push")
	}
	if pr {
		phases = append(phases, "pr")
	}
	a.emit(object{"kind": "action_started", "phases": phases})
	if push && a.branch == "" && !feature {
		return nil, a.managerError("runStackedAction", "Cannot push from detached HEAD.")
	}
	if pr && a.repo.host == "" {
		_, err := a.s.supportedPullForge(ctx, a.cwd, "")
		return nil, err
	}
	if pr && !feature && !pub.head.cross && pub.head.branch == a.base(ctx, pub.head, pub.upstream) {
		existing, err := a.open(ctx, pub.head)
		if err != nil {
			return nil, a.managerError("runStackedAction", err.Error())
		}
		if existing == nil {
			return nil, a.managerError("runStackedAction", pub.head.branch+" is the base branch. Check out a feature branch to create a PR.")
		}
	}
	skipped := func() object { return object{"status": "skipped_not_requested"} }
	result := object{"action": a.action, "branch": skipped(), "commit": skipped(), "push": skipped(), "pr": skipped()}
	if commit {
		if err := a.commitChanges(ctx, feature, result); err != nil {
			return nil, err
		}
		pub = a.publication(ctx, true)
	}
	if push {
		a.start("push", "Pushing...")
		if pub.head.remote == "" {
			return nil, &rpcFailure{object{"_tag": "GitCommandError", "operation": "GitVcsDriver.pushCurrentBranch", "command": "git", "argumentCount": 1, "cwd": a.cwd, "detail": "Cannot push because no git remote is configured for this repository."}}
		}
		dest := pub.head.remote + "/" + pub.head.branch
		step := object{"status": "skipped_up_to_date", "branch": a.branch, "upstreamBranch": dest}
		if pub.push || pub.track || gitRead(ctx, a.cwd, "config", "--get", "remote."+pub.head.remote+".pushurl") != "" {
			if err := a.pushBranch(ctx, pub, nil, gitOptions{limit: 1 << 20, worktreeProcess: true}); err != nil {
				return nil, err
			}
			step["status"], step["setUpstream"] = "pushed", pub.track
		}
		result["push"] = step
	}
	if pr {
		a.start("pr", "Preparing PR...")
		result["pr"], err = a.pullRequest(ctx, pub)
		if err != nil {
			return nil, err
		}
	}
	result["toast"] = a.toast(ctx, pub, result)
	return result, nil
}

func (a *gitAction) pullRequest(ctx context.Context, pub pullPublication) (object, error) {
	head := pub.head
	existing, err := a.open(ctx, head)
	if err != nil {
		return nil, a.managerError("runPrStep", err.Error())
	}
	status := "opened_existing"
	if existing == nil {
		base := a.base(ctx, head, pub.upstream)
		a.start("pr", "Generating PR content...")
		ref := gitRead(ctx, a.cwd, "rev-parse", "--verify", "--quiet", "--end-of-options", "refs/remotes/"+primaryPullRemote(ctx, a.cwd)+"/"+base+"^{commit}")
		if ref == "" {
			ref = gitRead(ctx, a.cwd, "rev-parse", "--verify", "--quiet", "--end-of-options", base+"^{commit}")
		}
		if ref == "" {
			return nil, a.managerError("runPrStep", "Could not resolve the base branch "+base+".")
		}
		span := ref + "...HEAD"
		text, err := a.generate(ctx, "GitPullText", "generatePrContent",
			"{{branch}}", head.branch, "{{base}}", base,
			"{{commits}}", guidePromptSection(gitRead(ctx, a.cwd, "log", "--oneline", ref+"..HEAD", "--"), 12000),
			"{{summary}}", guidePromptSection(gitRead(ctx, a.cwd, "diff", "--stat", span, "--"), 12000),
			"{{patch}}", guidePromptSection(gitRead(ctx, a.cwd, "diff", "--no-ext-diff", "--no-textconv", span, "--"), 40000),
		)
		if err != nil {
			return nil, err
		}
		text["title"] = str(text, "title")
		text["body"] = strings.TrimSpace(rawString(text, "body"))
		a.start("pr", "Creating pull request...")
		if f := a.postPull(ctx, text, head, base); f != nil {
			return nil, githubProviderError(a.cwd, head.branch, "createChangeRequest", f)
		}
		status = "created"
		existing, _ = a.open(ctx, head)
		if existing == nil {
			return object{"status": status, "baseBranch": base, "headBranch": head.branch, "title": text["title"]}, nil
		}
	}
	step := object{"status": status}
	for _, key := range []string{"url", "number", "title", "baseBranch", "headBranch"} {
		step[key] = existing.summary[key]
	}
	return step, nil
}

func (a *gitAction) toast(ctx context.Context, pub pullPublication, result object) object {
	pr, commit, push := asObject(result["pr"]), asObject(result["commit"]), asObject(result["push"])
	title, detail := "Done", ""
	cta := object{"kind": "none"}
	sha := utf16Prefix(str(commit, "commitSha"), 7)
	switch {
	case pr["status"] == "created" || pr["status"] == "opened_existing":
		title = "Created PR"
		if pr["status"] == "opened_existing" {
			title = "Opened PR"
		}
		if n := pr["number"]; n != nil {
			title += fmt.Sprintf(" #%v", n)
		}
		detail = str(pr, "title")
		if u := str(pr, "url"); u != "" {
			cta = object{"kind": "open_pr", "label": "View PR", "url": u}
		}
	case push["status"] == "pushed":
		title = "Pushed"
		if sha != "" {
			title += " " + sha
		}
		title += " to " + str(push, "upstreamBranch")
		detail = str(commit, "subject")
		if a.branch != statusDefaultBranch(ctx, a.cwd, primaryPullRemote(ctx, a.cwd)) {
			cta = object{"kind": "run_action", "label": "Create PR", "action": object{"kind": "create_pr"}}
			if a.repo.host != "" && asObject(result["branch"])["status"] != "created" {
				if open, _ := a.open(ctx, pub.head); open != nil {
					cta = object{"kind": "open_pr", "label": "View PR", "url": open.summary["url"]}
				}
			}
		}
	case sha != "":
		title = "Committed " + sha
		detail = str(commit, "subject")
		if a.action == "commit" {
			cta = object{"kind": "run_action", "label": "Push", "action": object{"kind": "push"}}
		}
	}
	toast := object{"title": title, "cta": cta}
	if detail != "" {
		if jsLength(detail) > 72 {
			detail = strings.TrimRight(utf16Prefix(detail, 69), jsWhitespace) + "..."
		}
		toast["description"] = detail
	}
	return toast
}
