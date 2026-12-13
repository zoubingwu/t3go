package server

import (
	"context"
	"errors"
	"os/exec"
	"runtime"
	"time"
)

// A gate runs in the server shell, outside the agent's runtime restrictions.
func (s *Server) gateDenial(canRunShell bool) string {
	if !canRunShell {
		return "Scheduled gate scripts require terminal access."
	}
	if s.policy.clampMode("full-access") != "full-access" {
		return s.policy.refuse("scheduled gate scripts", "").Error()
	}
	return ""
}

// A nonzero exit skips this occurrence without changing the last run's outcome.
func (s *Server) checkScheduleGate(ctx context.Context, task object, script string) (bool, *string) {
	failure := func(message string) (bool, *string) { return false, &message }
	if reason := s.gateDenial(true); reason != "" {
		return failure(reason)
	}
	project := rawString(task, "projectId")
	worktree := ""
	if task["threadId"] != nil {
		err := s.exportReaders.QueryRowContext(ctx, `SELECT project_id,coalesce(json_extract(payload_json,'$.worktreePath'),'')
 FROM orchestration_v2_projection_threads WHERE thread_id=? AND deleted_at IS NULL`, task["threadId"]).Scan(&project, &worktree)
		if err != nil {
			return failure("Could not find the thread for the gate script.")
		}
	} else if strategy := asObject(task["workspaceStrategy"]); strategy["type"] == "existing_worktree" {
		worktree = rawString(strategy, "worktreePath")
	}
	var root string
	err := s.exportReaders.QueryRowContext(ctx, "SELECT workspace_root FROM projection_projects WHERE project_id=? AND deleted_at IS NULL", project).Scan(&root)
	if (err != nil || root == "") && worktree == "" {
		return failure("Could not find the project folder for the gate script.")
	}
	cwd := worktree
	if cwd == "" {
		cwd = root
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	run := func(dir string) error {
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", script)
		if runtime.GOOS == "windows" {
			cmd = exec.CommandContext(ctx, "cmd.exe", "/d", "/s", "/c", script)
		}
		cmd.Dir = dir
		isolateWorktreeProcess(cmd)
		return cmd.Run()
	}
	err = run(cwd)
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) && task["threadId"] != nil && root != "" && cwd != root && ctx.Err() == nil {
		err = run(root)
	}
	if ctx.Err() != nil {
		return failure("Gate script timed out after 60 seconds.")
	}
	if err != nil && !errors.As(err, &exit) {
		return failure("Gate script could not run: " + err.Error())
	}
	return err == nil, nil
}
