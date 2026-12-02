package server

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
)

//go:embed mcp_worktree_handoff_tool.json
var mcpWorktreeHandoffSchema []byte

func handoffFailure(prefix string, err error) object {
	detail := taskErrorDetail(err)
	var f *rpcFailure
	if errors.As(err, &f) && f.value["_tag"] == "OrchestrationV2DispatchCommandError" {
		if cause := asObject(f.value["cause"]); cause["message"] != nil {
			detail = rawString(cause, "message")
		}
	}
	if errors.As(err, &f) && f.value["_tag"] == "GitCommandError" && !strings.HasPrefix(rawString(f.value, "operation"), "TaskFolders.") {
		detail = fmt.Sprintf("Git command failed in %s (%s): %s", f.value["operation"], f.value["cwd"], detail)
		if reason := rawString(f.value, "reason"); reason != "" {
			detail += " (" + reason + ")"
		}
	}
	return worktreeStatusFailure("operation_failed", prefix+": "+detail)
}

func handoffTarget(id string, thread object, recheck bool) object {
	if thread == nil || thread["deletedAt"] != nil {
		return worktreeStatusFailure("thread_not_found", "Thread '"+id+"' was not found.")
	}
	if path, ok := thread["worktreePath"].(string); ok {
		return worktreeStatusFailure("already_in_worktree", "Thread '"+id+"' is already attached to worktree '"+path+"'.")
	}
	if thread["archivedAt"] != nil {
		if recheck {
			return worktreeStatusFailure("invalid_request", "Thread '"+id+"' was archived while the worktree was being created; the handoff was rolled back.")
		}
		return worktreeStatusFailure("invalid_request", "Thread '"+id+"' is archived and cannot be handed off to a worktree.")
	}
	return nil
}

func (s *Server) mcpWorktreeHandoff(ctx context.Context, caller mcpCaller, args object) object {
	thread, refusal := s.mcpActiveCaller(ctx, caller, true)
	if refusal != nil {
		return mcpQueueError(refusal)
	}
	id := caller.thread
	if _, busy := s.handoffThreads.LoadOrStore(id, struct{}{}); busy {
		return worktreeStatusFailure("handoff_in_progress", "A worktree handoff is already in progress for thread '"+id+"'.")
	}
	defer s.handoffThreads.Delete(id)
	if failure := handoffTarget(id, thread, false); failure != nil {
		return failure
	}
	projectID := rawString(thread, "projectId")
	project, err := projectFrom(s.exportReaders, projectID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && project["deletedAt"] != nil {
		return worktreeStatusFailure("project_not_found", "Project '"+projectID+"' was not found for thread '"+id+"'.")
	}
	if err != nil {
		return handoffFailure("Unable to read project "+projectID, err)
	}
	w := launchWorkspace{s: s, root: rawString(project, "workspaceRoot"), thread: id, project: projectID, asker: id}
	base, fromOrigin, failure := w.createHandoffWorkspace(ctx, args)
	if failure != nil {
		return failure
	}
	if failure := w.bindHandoffWorkspace(caller.namespace, args); failure != nil {
		w.rollback(s.ctx, false)
		return failure
	}
	return w.finishHandoff(project, args, base, fromOrigin)
}

func (w *launchWorkspace) createHandoffWorkspace(ctx context.Context, args object) (string, bool, object) {
	plan, err := w.s.selectedTaskPlan(ctx, w.project, "", nil)
	if err != nil {
		return "", false, handoffFailure("Unable to read the project's repositories", err)
	}
	repo := plan == nil || plan.ProjectIsWorktree
	common := gitRead(ctx, w.root, "rev-parse", "--path-format=absolute", "--git-common-dir")
	base, branch := rawString(args, "baseRef"), rawString(args, "branch")
	if repo {
		if common == "" {
			return "", false, worktreeStatusFailure("invalid_request", "Project workspace '"+w.root+"' is not a git repository.")
		}
		if taskHasCommit(ctx, w.root, "refs/heads/"+branch) {
			msg := "Branch '" + branch + "' already exists"
			tail := " first."
			if path := gitWorktrees(ctx, w.root, common)[branch]; path != "" {
				msg += " and is checked out at '" + path + "'"
				tail = " and its worktree first."
			}
			return "", false, worktreeStatusFailure("invalid_request", msg+". Choose a different branch name, or delete the existing branch"+tail)
		}
		if base == "" {
			base = gitRead(ctx, w.root, "branch", "--show-current")
			if base == "" {
				return "", false, worktreeStatusFailure("invalid_request", "Could not determine the current branch of the project workspace (detached HEAD?). Pass baseRef explicitly.")
			}
		}
	} else if base == "" {
		base = "HEAD"
	}
	settings, err := w.s.settings()
	if err != nil {
		return "", false, handoffFailure("Unable to read server settings", err)
	}
	fromOrigin, specified := args["startFromOrigin"].(bool)
	if !specified {
		fromOrigin = taskStartsFromOrigin(settings, w.project)
	}
	r := gitInput{cwd: w.root, name: base, baseRef: base, newRef: branch}
	startedFromOrigin := false
	if fromOrigin && repo {
		sha, remote, err := fetchWorkspaceBase(ctx, w.root, base)
		if err != nil {
			return "", false, handoffFailure("Unable to fetch the remote base of '"+base+"'", err)
		}
		if sha != "" {
			r.name, r.baseRef, startedFromOrigin = sha, remote, true
		}
	}
	var created object
	if plan == nil {
		created, err = w.s.createStandaloneWorktree(ctx, r, realOrClean(common), w.project)
	} else {
		plan.layoutRefusal = w.projectCommandRefusal
		created, err = w.s.createPlannedWorktree(ctx, plan, r, true, settings, fromOrigin, rawString(args, "baseRef"))
		startedFromOrigin = !plan.laidOutByProject && (startedFromOrigin || plan.repositoriesStartedFromOrigin)
	}
	if err != nil {
		return "", false, handoffFailure("Unable to create the worktree", err)
	}
	tree := asObject(created["worktree"])
	w.createdPlan, w.createdPath, w.createdBranch = plan, rawString(tree, "path"), rawString(tree, "refName")
	return base, startedFromOrigin, nil
}

func (w *launchWorkspace) bindHandoffWorkspace(namespace string, args object) object {
	token := uuid.NewString()
	prefix := "mcp:" + namespace + ":"
	w.command = "command:" + prefix + "worktree-handoff:" + token
	// Once Git has created the checkout, finish the binding even if the old session disconnects.
	thread, err := w.s.mcpCallingThread(w.s.ctx, w.thread)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return handoffFailure("Unable to read thread "+w.thread, err)
	}
	if failure := handoffTarget(w.thread, thread, true); failure != nil {
		return failure
	}
	cmd := object{"type": "thread.metadata.update", "threadId": w.thread, "commandId": w.command, "expectedWorktreePath": nil, "worktreePath": w.createdPath, "branch": w.createdBranch}
	prompt, resume := args["continuationPrompt"].(string)
	if resume {
		cmd["continuation"] = object{"messageId": "message:" + prefix + "worktree-continuation:" + token, "text": prompt}
	}
	if _, err = w.s.dispatch(cmd); err != nil {
		return handoffFailure("Unable to re-point the thread at the worktree", err)
	}
	return nil
}

func (w launchWorkspace) finishHandoff(project, args object, base string, startedFromOrigin bool) object {
	w.s.changedStatus(w.createdPath)
	continuation := object{"status": "skipped"}
	note := "Handoff recorded. Changing the workspace detaches this provider session, so the current turn ends shortly after this call; the conversation continues inside the worktree when the thread receives its next message. Pass continuationPrompt to resume automatically. The worktree is not removed automatically when the thread is deleted."
	if args["continuationPrompt"] != nil {
		var started bool
		err := w.s.exportReaders.QueryRow("SELECT EXISTS(SELECT 1 FROM orchestration_events WHERE command_id=? AND event_type='run.created' AND json_extract(payload_json,'$.status')!='queued')", w.command).Scan(&started)
		if err != nil {
			return handoffFailure("Unable to read scheduled continuation", err)
		}
		delivery := "queued"
		if started {
			delivery = "started"
		}
		continuation = object{"status": "scheduled", "delivery": delivery}
		note = "Handoff recorded. Changing the workspace detaches this provider session, so the current turn ends shortly after this call; the queued continuation prompt then starts the next turn inside the worktree with the conversation preserved. The worktree is not removed automatically when the thread is deleted."
	}
	setup := object{"status": "skipped"}
	if args["runSetupScript"] != false {
		reason, belowFullAccess := w.projectCommandPermission()
		switch {
		case reason == "":
			setup = w.startHandoffSetup(project)
		case belowFullAccess:
			note += " Project setup scripts do not run for a handoff from a thread below Full access."
		}
	}
	result := object{"worktreePath": w.createdPath, "branch": w.createdBranch, "baseRef": base, "startedFromOrigin": startedFromOrigin, "setupScript": setup, "continuation": continuation, "note": note}
	return mcpToolResult(mcpResultJSON(storageContracts.Roots["peer-result:t3_worktree_handoff"], result))
}

func (w launchWorkspace) startHandoffSetup(project object) object {
	script, err := w.s.worktreeSetupScript(project)
	if err == nil && script == nil {
		return object{"status": "no-script"}
	}
	if err == nil {
		err = w.s.launchProjectScript(w.thread, w.root, w.createdPath, script, true, nil, nil)
	}
	if err != nil {
		return object{"status": "failed", "detail": err.Error()}
	}
	return object{"status": "started", "scriptName": script["name"], "terminalId": "setup-" + rawString(script, "id")}
}
