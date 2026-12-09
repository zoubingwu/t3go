package server

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/google/uuid"
)

const moveWorkspaceCommand = "thread.workspace.move"

func workspaceGuard(q queryer, t object, sibling bool) (string, error) {
	id := rawString(t, "id")
	if t["archivedAt"] == nil {
		busy, err := threadBusy(q, id)
		if err != nil {
			return "", err
		}
		if busy {
			if sibling {
				return fmt.Sprintf("%q is still working in this project. Finish or stop it first.", t["title"]), nil
			}
			return "Finish or stop the thread's current work before moving it.", nil
		}
	}
	var capture bool
	err := q.QueryRow("SELECT EXISTS(SELECT 1 FROM orchestration_v2_effect_outbox WHERE thread_id=? AND status IN ('pending','running') AND effect_type='checkpoint.capture')", id).Scan(&capture)
	if capture {
		if sibling {
			return fmt.Sprintf("%q is still saving a checkpoint. Try again after it finishes.", t["title"]), nil
		}
		return "This thread is still saving a checkpoint. Try again after it finishes.", nil
	}
	return "", err
}

func movableThread(t object) string {
	if t == nil || t["deletedAt"] != nil || t["archivedAt"] != nil {
		return "Thread is unavailable."
	}
	state := asObject(t["handoff"])["state"]
	if asObject(t["lineage"])["relationshipToParent"] == "subagent" || state == "pending" || state == "departing" || state == "departed" {
		return "This thread cannot change workspace."
	}
	return ""
}

func moveRefusal(reason string) error { return scratchFailure("ThreadWorkspaceError", reason, nil) }

func (s *Server) moveWorkspace(id string, target object) (object, error) {
	s.workspaceMoveMu.Lock()
	defer s.workspaceMoveMu.Unlock()
	t, err := threadRow(s.exportReaders, id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if reason := movableThread(t); reason != "" {
		return nil, moveRefusal(reason)
	}
	if msg, err := workspaceGuard(s.exportReaders, t, false); err != nil {
		return nil, err
	} else if msg != "" {
		return nil, moveRefusal(msg)
	}
	project := rawString(t, "projectId")
	switch target["type"] {
	case "scratch":
		p, err := s.ensureScratch()
		if err != nil {
			return nil, err
		}
		project = rawString(p, "projectId")
	case "project":
		project = rawString(target, "projectId")
	}
	p, err := projectFrom(s.exportReaders, project)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if p == nil || p["deletedAt"] != nil || p["archivedAt"] != nil {
		return nil, moveRefusal("The destination project is unavailable.")
	}
	root := rawString(p, "workspaceRoot")
	cwd := root
	var worktree any
	scratch, err := s.scratchRoot()
	if err != nil {
		return nil, err
	}
	if target["type"] == "directory" || target["type"] == "project-directory" {
		path := expandHome(rawString(target, "path"))
		if !filepath.IsAbs(path) {
			return nil, moveRefusal("Enter an absolute path on the thread's machine.")
		}
		if target["type"] == "project-directory" {
			if root == scratch || t["worktreePath"] != nil {
				return nil, moveRefusal("This thread does not use the project directory.")
			}
			return s.repairWorkspace(project, root, path, id)
		}
		cwd, err = filepath.EvalSymlinks(path)
		if err != nil {
			return nil, scratchFailure("ThreadWorkspaceError", "The destination directory is unavailable: "+path, reviewFileCause(err, "realPath", path))
		}
		worktree = cwd
	} else if root == scratch {
		cwd = rawString(t, "worktreePath")
		info, err := os.Stat(cwd)
		if project != t["projectId"] || err != nil || !info.IsDir() {
			cwd, err = s.allocateScratch(root, id, rawString(t, "title"))
			if err != nil {
				return nil, err
			}
		}
		worktree = cwd
	}
	if err = s.moveWorkspaceThread(t, project, worktree); err != nil {
		return nil, err
	}
	s.notify("scheduledTasks")
	return object{"projectId": project, "cwd": cwd}, nil
}

func (s *Server) moveWorkspaceThread(t object, project string, worktree any) error {
	input := object{"type": moveWorkspaceCommand, "threadId": t["id"], "commandId": "thread-workspace-move:" + uuid.NewString(), "projectId": project, "worktreePath": worktree, "expectedProjectId": t["projectId"], "expectedWorktreePath": t["worktreePath"]}
	if err := s.ensureLegacyTranscript(rawString(t, "id")); err != nil {
		return err
	}
	_, err := s.changeThreadSidebar(input)
	if err != nil {
		cause := projectErrorCause(err)
		msg, ok := cause["cause"].(string)
		if !ok {
			msg = "Could not change the thread's workspace."
		}
		return scratchFailure("ThreadWorkspaceError", msg, cause)
	}
	return nil
}

func (s *Server) repairWorkspace(project, oldRoot, path, id string) (object, error) {
	rooted, err := storedObjects(s.exportReaders, "OrchestrationV2AppThreadJson", `SELECT payload_json FROM orchestration_v2_projection_threads WHERE project_id=? AND deleted_at IS NULL AND json_extract(payload_json,'$.worktreePath') IS NULL AND json_extract(payload_json,'$.lineage.relationshipToParent') IS NOT 'subagent' ORDER BY thread_id`, project)
	if err != nil {
		return nil, err
	}
	for _, t := range rooted {
		if t["id"] == id {
			continue
		}
		if reason, err := workspaceGuard(s.exportReaders, t, true); err != nil {
			return nil, err
		} else if reason != "" {
			return nil, moveRefusal(reason)
		}
	}
	p, err := s.applyProjectMutation(object{"type": "project.update", "commandId": "repair-project-directory:" + uuid.NewString(), "projectId": project, "workspaceRoot": path, "expectedMissingWorkspaceRoot": oldRoot})
	if err != nil {
		cause := projectErrorCause(err)
		msg := "Could not change the project folder."
		if cause["name"] == "ProjectInvalidError" {
			msg = rawString(cause, "message")
		}
		return nil, scratchFailure("ThreadWorkspaceError", msg, cause)
	}
	for _, t := range rooted {
		if t["archivedAt"] == nil {
			if err := s.moveWorkspaceThread(t, project, nil); err != nil {
				return nil, err
			}
		}
	}
	return object{"projectId": project, "cwd": p["workspaceRoot"]}, nil
}

func (c sidebarCommand) planWorkspaceMove(tx *sql.Tx, t, input object, ts string) ([]threadChange, string, error) {
	if reason := movableThread(t); reason != "" {
		return nil, reason, nil
	}
	if t["projectId"] != input["expectedProjectId"] || t["worktreePath"] != input["expectedWorktreePath"] {
		return nil, "The thread's workspace changed. Try again.", nil
	}
	if reason, err := workspaceGuard(tx, t, false); reason != "" || err != nil {
		return nil, reason, err
	}
	p, err := projectFrom(tx, rawString(input, "projectId"))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, "", err
	}
	if p == nil || p["archivedAt"] != nil || p["deletedAt"] != nil {
		return nil, "The destination project is unavailable.", nil
	}
	cwd := rawString(input, "worktreePath")
	if cwd == "" {
		cwd = rawString(p, "workspaceRoot")
	}
	if st, err := os.Stat(cwd); err != nil || !st.IsDir() {
		return nil, "The destination directory is unavailable: " + cwd, nil
	}
	if t["projectId"] != input["projectId"] || t["worktreePath"] != input["worktreePath"] {
		t["branch"], t["branchPullRequest"], t["updatedAt"] = nil, nil, ts
	}
	t["projectId"], t["worktreePath"] = input["projectId"], input["worktreePath"]
	_, err = tx.Exec("UPDATE scheduled_tasks SET project_id=? WHERE thread_id=? AND project_id!=?", t["projectId"], c.thread, t["projectId"])
	if err != nil {
		return nil, "", err
	}
	return c.workspaceDetach(tx, t, ts)
}
