package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"modernc.org/sqlite"
)

func promotionError(msg string, cause object) error {
	return scratchFailure("ScratchThreadPromotionError", msg, cause)
}

func threadBusy(q queryer, id string) (bool, error) {
	var busy bool
	err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_runs WHERE thread_id=?1 AND status NOT IN ('completed','failed','cancelled','interrupted','rolled_back')) OR EXISTS(SELECT 1 FROM orchestration_v2_projection_runtime_requests WHERE thread_id=?1 AND status='pending')`, id).Scan(&busy)
	return busy, err
}

func adoptThreadFolder(tx *sql.Tx, t, cmd object) error {
	id, project := rawString(t, "id"), rawString(cmd, "projectId")
	if busy, err := threadBusy(tx, id); err != nil {
		return err
	} else if busy {
		return fmt.Errorf("Thread %s still has work in progress. Finish or stop it first.", id)
	}
	var root string
	if err := tx.QueryRow("SELECT workspace_root FROM projection_projects WHERE project_id=? AND deleted_at IS NULL", project).Scan(&root); err != nil {
		return err
	}
	folder := rawString(t, "worktreePath")
	if folder == "" {
		if err := tx.QueryRow("SELECT workspace_root FROM projection_projects WHERE project_id=?", t["projectId"]).Scan(&folder); err != nil {
			return err
		}
	}
	if folder != root {
		return fmt.Errorf("Thread %s does not work in %s.", id, root)
	}
	t["projectId"], t["worktreePath"] = project, nil
	return nil
}

type promotionMember struct{ id, title string }

func folderCompareKey(path string) string {
	path = strings.Trim(path, jsWhitespace)
	if path != "/" && path != "\\" && !(len(path) == 3 && winDrive.MatchString(path)) {
		separators := `/\`
		if strings.HasPrefix(path, "/") {
			separators = "/"
		}
		if trimmed := strings.TrimRight(path, separators); trimmed != "" {
			if len(trimmed) == 2 && winDrive.MatchString(trimmed) {
				trimmed += `\`
			}
			path = trimmed
		}
	}
	if winDrive.MatchString(path) || strings.HasPrefix(path, `\\`) {
		return strings.ToLower(strings.ReplaceAll(path, "/", "\\"))
	}
	return path
}

func (s *Server) promotionMembers(t object, folder, scratchOwner string) ([]promotionMember, error) {
	members := []promotionMember{}
	first := ""
	if scratchOwner != "" && t["projectId"] == scratchOwner {
		first = rawString(t, "id")
		members = append(members, promotionMember{first, rawString(t, "title")})
	}
	rows, err := s.db.Query(`SELECT thread_id,title,json_extract(payload_json,'$.worktreePath') FROM orchestration_v2_projection_threads
WHERE deleted_at IS NULL AND project_id=? AND thread_id!=?
AND CASE WHEN json_valid(payload_json) THEN lower(rtrim(replace(trim(json_extract(payload_json,'$.worktreePath')),'\','/'),'/')) END=lower(rtrim(replace(trim(?),'\','/'),'/'))
ORDER BY archived_at IS NOT NULL,updated_at,thread_id`, scratchOwner, first, folder)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	key := folderCompareKey(folder)
	for rows.Next() {
		var member promotionMember
		var cwd string
		if err = rows.Scan(&member.id, &member.title, &cwd); err != nil {
			return nil, err
		}
		if folderCompareKey(cwd) == key {
			members = append(members, member)
		}
	}
	return members, rows.Err()
}

func (s *Server) promoteScratch(ctx context.Context, id string) (object, error) {
	t, err := threadRow(s.db, id)
	if errors.Is(err, sql.ErrNoRows) || err == nil && t["deletedAt"] != nil {
		return nil, promotionError("Thread not found.", nil)
	}
	if err != nil {
		return nil, promotionError("Could not read the thread.", sqliteFailure(err))
	}
	var root string
	err = s.db.QueryRow("SELECT workspace_root FROM projection_projects WHERE project_id=? AND deleted_at IS NULL", t["projectId"]).Scan(&root)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, promotionError("Could not read the thread's project.", sqliteFailure(err))
	}
	folder := rawString(t, "worktreePath")
	if folder == "" {
		folder = root
	}
	scratch, _ := s.scratchRoot()
	if scratch == "" || folder == "" || realOrClean(filepath.Dir(folder)) != realOrClean(scratch) || root != scratch && root != folder {
		return nil, promotionError("Only a No project thread with its own folder can become a project.", nil)
	}
	owner, err := s.projectOwnerAt(scratch)
	if err != nil {
		return nil, promotionError("Could not read the threads in this folder.", sqliteFailure(err))
	}
	members, err := s.promotionMembers(t, folder, owner)
	if err != nil {
		return nil, promotionError("Could not read the threads in this folder.", sqliteFailure(err))
	}
	for _, m := range members {
		if busy, err := threadBusy(s.db, m.id); err != nil {
			return nil, promotionError(fmt.Sprintf("Could not read %q.", m.title), sqliteFailure(err))
		} else if busy {
			return nil, promotionError("\""+m.title+"\" is still working. Finish or stop it first.", nil)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	project, _, err := s.bootstrapProject(folder, rawString(t, "title"), "scratch-promotion-project:")
	if err != nil {
		return nil, promotionError("Could not create the project.", projectErrorCause(err))
	}
	if err = s.movePromotionMembers(members, project); err != nil {
		return nil, err
	}
	return object{"projectId": project}, nil
}

func (s *Server) movePromotionMembers(members []promotionMember, project string) error {
	if len(members) == 0 {
		return nil
	}
	ids := make([]string, len(members))
	for i, m := range members {
		ids[i] = m.id
	}
	change, err := s.db.Exec("UPDATE scheduled_tasks SET project_id=?1 WHERE project_id!=?1 AND thread_id IN (SELECT value FROM json_each(?2))", project, jsonValue(ids))
	if err != nil {
		return promotionError("Could not move the thread's scheduled tasks.", namedCause("ScheduledTaskError", "Could not move the thread's schedule tasks.", sqliteFailure(err)))
	}
	if n, _ := change.RowsAffected(); n > 0 {
		s.notify("scheduledTasks")
	}
	for _, m := range members {
		cmd := "scratch-promotion:" + uuid.NewString()
		err := s.ensureLegacyTranscript(m.id)
		if err == nil {
			_, err = s.commitThreadCommand(object{"type": "thread.project.adopt-folder", "threadId": m.id, "commandId": cmd, "projectId": project})
		}
		if err != nil {
			cause := namedCause("OrchestratorDispatchError", "Failed to dispatch orchestration command thread.project.adopt-folder ("+cmd+").", nil)
			var writeErr *sqlite.Error
			if errors.As(err, &writeErr) {
				inner := namedCause("ProjectionStoreApplyEventError", "Failed to apply orchestration projection event thread.metadata-updated.", sqliteFailure(err))
				cause["cause"] = namedCause("EventSinkWriteError", "Failed to write 1 orchestration V2 event(s).", inner)
			} else {
				cause["cause"] = err.Error()
			}
			return promotionError("Could not move \""+m.title+"\". Try again.", cause)
		}
	}
	return nil
}
