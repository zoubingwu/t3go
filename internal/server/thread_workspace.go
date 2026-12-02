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
	origin                                *mcpLaunchOrigin
	s                                     *Server
	project, title, root, command, thread string
	strategy                              object
	files                                 *attachmentClaim
	setup                                 *worktreeSetup
	createdPath, createdBranch            string
	setupTerminal, reuseBase, asker       string
	createdPlan                           *taskPlan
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
			sha, _, _ := fetchWorkspaceBase(ctx, w.root, base)
			found = sha != ""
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

func fetchWorkspaceBase(ctx context.Context, cwd, base string) (string, string, error) {
	remotes := strings.Split(gitRead(ctx, cwd, "remote"), "\n")
	remote, branch := "origin", base
	local := "refs/heads/" + base
	list := gitRead(ctx, cwd, "for-each-ref", "--format=%(refname)%09%(upstream:remotename)%09%(upstream:remoteref)", local)
	found := false
	for line := range strings.SplitSeq(list, "\n") {
		parts := strings.Split(line, "\t")
		if len(parts) != 3 || parts[0] != local {
			continue
		}
		found = true
		if tracked, ok := strings.CutPrefix(parts[2], "refs/heads/"); ok && slices.Contains(remotes, parts[1]) {
			remote, branch = parts[1], tracked
		}
		break
	}
	if !found {
		if name := remoteOf(base, remotes); name != "" {
			remote, branch = name, strings.TrimPrefix(base, name+"/")
		}
	}
	if !slices.Contains(remotes, remote) || branch == "HEAD" || strings.HasPrefix(branch, "-") || gitRun(ctx, cwd, 5*time.Second, "check-ref-format", "refs/heads/"+branch).code != 0 {
		return "", "", nil
	}
	target := "refs/remotes/" + remote + "/" + branch
	args := []string{"fetch", "--quiet", "--no-tags", "--", remote, "+refs/heads/" + branch + ":" + target}
	fetch := func() gitOutput {
		return gitExec(ctx, cwd, 5*time.Minute, gitOptions{env: gitFetchEnvironment, limit: 1_000_000}, args...)
	}
	o := fetch()
	if o.code != 0 && pullRefLock.MatchString(o.stderr) {
		o = fetch()
	}
	if o.code != 0 {
		if slices.Contains(strings.Split(strings.ReplaceAll(o.stderr, "\r\n", "\n"), "\n"), "fatal: couldn't find remote ref refs/heads/"+branch) {
			return "", "", nil
		}
		failure := gitTransferFailure(o, cwd, args, "GitVcsDriver.fetchRemote", "git fetch "+remote+" failed")
		delete(failure.value, "reason")
		return "", "", failure
	}
	sha := gitRead(ctx, cwd, "rev-parse", "--verify", "--quiet", target+"^{commit}")
	return sha, target, nil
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

func (w *launchWorkspace) provision(ctx context.Context) (string, error) {
	if w.reuseBase != "" {
		return rawString(w.strategy, "worktreePath"), nil
	}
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
	r := gitInput{setup: w.setup, cwd: w.root, newRef: name, name: base, baseRef: base}
	origin := w.strategy["startFromOrigin"] == true
	fetch := origin && (p == nil || p.ProjectIsWorktree) && primaryWorktreeRemote(ctx, w.root) != ""
	if fetch {
		w.setup.stage("fetch", "running", nil)
	} else {
		w.setup.stage("fetch", "skipped", nil)
	}
	if p == nil || p.ProjectIsWorktree {
		if fetch {
			if sha, ref, _ := fetchWorkspaceBase(ctx, w.root, base); sha != "" {
				r.name, r.baseRef = sha, ref
			}
			w.setup.stage("fetch", "done", nil)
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
	if err := ctx.Err(); err != nil {
		return "", err
	}
	w.setup.stage("checkout", "running", nil)
	var result object
	if p != nil {
		p.layoutRefusal = w.projectCommandRefusal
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
	w.createdPath, w.createdBranch, w.createdPlan = path, rawString(tree, "refName"), p
	w.setup.checkout(path, tree["refName"])
	if err := ctx.Err(); err != nil {
		return "", err
	}
	_, err = w.s.dispatch(object{"type": "thread.metadata.update", "threadId": w.thread, "commandId": w.command + ":workspace", "branch": tree["refName"], "worktreePath": path})
	if err != nil {
		return "", err
	}
	return path, nil
}

func (w launchWorkspace) start() {
	w.s.jobs.Add(1)
	go func() {
		defer w.s.jobs.Done()
		if _, err := w.prepare(w.s.ctx, nil); err != nil {
			fmt.Fprintln(os.Stderr, "Preparing thread worktree:", taskErrorDetail(err))
		}
	}()
}

func (w launchWorkspace) prepare(ctx context.Context, t *turn) (path string, err error) {
	ctx, track := w.beginSetup(ctx)
	w.setup = track
	if track != nil {
		stop := track.cancel
		defer stop()
		defer close(track.done)
	}
	step := "provision worktree"
	recorded := false
	defer func() {
		if err == nil {
			return
		}
		if ctx.Err() != nil {
			err = errors.New("Workspace preparation failed: Worktree setup cancelled.")
			track.finish("cancelled", nil)
			if w.setupTerminal != "" {
				m := w.s.terminals
				m.mu.Lock()
				m.closeTerm(terminalKey{w.thread, w.setupTerminal}, true)
				m.mu.Unlock()
			}
		} else {
			err = fmt.Errorf("Workspace preparation failed during %s: %s", step, taskErrorDetail(err))
			track.finish("failed", clampProgressText(err.Error(), 1000))
		}
		if w.createdPath != "" && (!recorded || ctx.Err() != nil) {
			w.rollback(context.WithoutCancel(ctx), recorded)
		}
	}()
	if t != nil && w.strategy["type"] == "worktree" {
		if err = t.recordPreparation(w.command, "checkout", nil); err != nil {
			return "", err
		}
	}
	path, err = w.provision(ctx)
	if err != nil {
		return "", err
	}
	recorded = true
	hasWorktree := track != nil || w.strategy["worktreePath"] != nil
	if t != nil && hasWorktree {
		if err = t.recordPreparation(w.command, "setup", nil); err != nil {
			return "", err
		}
	}
	step = "run setup script"
	track.stage("setup-script", "running", nil)
	var async <-chan error
	if hasWorktree {
		async, err = w.setupScript(ctx, path)
		if err != nil {
			return "", err
		}
	}
	step = "release run"
	if err = track.releaseAgent(ctx); err != nil {
		return "", err
	}
	track.stage("agent", "running", nil)
	if t != nil {
		if err = t.recordPreparation(w.command, "ready", nil); err != nil {
			return "", err
		}
	}
	track.stage("agent", "done", nil)
	if async != nil {
		w.s.jobs.Go(func() {
			select {
			case e := <-async:
				scriptStageResult(track, e)
				track.finish("done", nil)
			case <-w.s.ctx.Done():
			}
		})
	} else {
		track.finish("done", nil)
	}
	return path, nil
}

func scriptStageResult(track *worktreeSetup, err error) error {
	if err == nil {
		track.stage("setup-script", "done", "exited with 0")
		return nil
	}
	message, _, _ := strings.Cut(err.Error(), " in '")
	detail := strings.TrimPrefix(message, "Setup script ")
	track.stage("setup-script", "failed", clampProgressText(detail, 200))
	return errors.New(message + ".")
}

func (w launchWorkspace) projectCommandRefusal() string {
	reason, _ := w.projectCommandPermission()
	return reason
}

func (w launchWorkspace) projectCommandPermission() (reason string, belowFullAccess bool) {
	thread, err := threadRow(w.s.exportReaders, w.thread)
	if err != nil || thread["deletedAt"] != nil {
		return "which this request is not permitted to run.", w.asker != ""
	}
	if origin := asObject(thread["linkOrigin"]); origin != nil && origin["access"] != "full-access" {
		return "which this request is not permitted to run.", false
	}
	if w.asker == "" {
		return "", false
	}
	const agentOnly = "which an agent can only have run from a thread in Full access. "
	if w.s.policy != nil {
		mode := rawString(asObject(w.s.policy.data["limits"]), "maxRuntimeMode")
		if mode != "" && mode != "full-access" {
			label := map[string]string{"approval-required": "Supervised", "auto-accept-edits": "Auto-accept edits", "auto": "Auto"}[mode]
			return fmt.Sprintf("%s%s limits threads to %s. Start the worktree thread yourself.", agentOnly, w.s.policy.data["organization"], label), true
		}
	}
	asker := thread
	if w.asker != w.thread {
		asker, err = threadRow(w.s.exportReaders, w.asker)
	}
	if err != nil || asker["deletedAt"] != nil || asker["runtimeMode"] != "full-access" || asker["interactionMode"] != "default" {
		return agentOnly + "Switch the calling thread to Full access, or start the worktree thread yourself.", true
	}
	return "", false
}

func (w *launchWorkspace) setupScript(ctx context.Context, path string) (<-chan error, error) {
	if w.projectCommandRefusal() != "" {
		w.setup.stage("setup-script", "skipped", nil)
		return nil, nil
	}
	projects, err := objects(w.s.exportReaders, "SELECT "+projectFields+" FROM projection_projects WHERE project_id=? AND deleted_at IS NULL", w.project)
	if err != nil {
		return nil, err
	}
	var script object
	if len(projects) > 0 {
		script, err = w.s.worktreeSetupScript(projects[0])
		if err != nil {
			return nil, err
		}
	}
	if script == nil {
		w.setup.stage("setup-script", "skipped", nil)
		return nil, nil
	}
	id := "setup-" + rawString(script, "id")
	done := make(chan error, 1)
	if err := w.s.launchProjectScript(w.thread, w.root, path, script, true, done, w.setup); err != nil {
		return nil, err
	}
	w.setupTerminal = id
	w.setup.update(func() {
		w.setup.view["setupScript"] = object{"terminalId": id, "name": script["name"], "command": script["command"]}
	})
	if script["async"] != false {
		return done, nil
	}
	select {
	case err := <-done:
		return nil, scriptStageResult(w.setup, err)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (w launchWorkspace) rollback(ctx context.Context, recorded bool) {
	root := w.createdPath
	if w.createdPlan != nil {
		root = w.createdPlan.Root
	}
	bindings, err := w.s.exportReaders.QueryContext(ctx, "SELECT json_extract(payload_json,'$.worktreePath') FROM orchestration_v2_projection_threads WHERE deleted_at IS NULL AND thread_id!=? AND json_extract(payload_json,'$.worktreePath') IS NOT NULL", w.thread)
	if err != nil {
		return
	}
	defer bindings.Close()
	root = realOrClean(root)
	for bindings.Next() {
		var path string
		if err := bindings.Scan(&path); err != nil || inDirectory(root, realOrClean(path)) {
			return
		}
	}
	if bindings.Err() != nil {
		return
	}
	if w.createdPlan != nil {
		err = w.s.clearTaskFolder(ctx, &w.createdPlan.taskCheckout, true, true, true, w.createdBranch, w.createdPlan.createdBranches)
	} else {
		err = removeGitWorktree(ctx, w.root, w.createdPath, true)
		if err == nil {
			gitRun(ctx, w.root, 10*time.Second, "branch", "-D", "--", w.createdBranch)
		}
	}
	if err == nil && recorded {
		_, err = w.s.dispatch(object{"type": "thread.metadata.update", "commandId": w.command + ":cancel-workspace", "threadId": w.thread, "expectedWorktreePath": w.createdPath, "branch": nil, "worktreePath": nil})
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "Clean up thread worktree:", err)
	}
}
