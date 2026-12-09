package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
)

const projectFields = `json_object('id',project_id,'title',title,'hasCustomTitle',json(iif(has_custom_title,'true','false')),'workspaceRoot',workspace_root,'repositoryIdentity',null,'faviconPath',favicon_path,'projectIcon',json(project_icon_json),'defaultModelSelection',json(default_model_selection_json),'defaultThreadEnvMode',default_thread_env_mode,'autoPull',json(iif(auto_pull,'true','false')),'scripts',json(scripts_json),'trackedFolders',json(tracked_folders_json),'pinnedAt',pinned_at,'archivedAt',archived_at,'createdAt',created_at,'updatedAt',updated_at,'deletedAt',deleted_at)`

func (s *Server) projects(shell bool) ([]object, error) {
	rows, err := projectRows(s.db, shell)
	if err == nil {
		for _, p := range rows {
			s.enrichProject(p)
			if shell {
				continue
			}
			if p["faviconPath"] == nil {
				if icon, _ := s.faviconPath(rawString(p, "workspaceRoot"), ""); icon != "" {
					p["faviconPath"] = icon
				}
			}
			s.scheduleFolderSync(p)
		}
	}
	return rows, err
}
func projectRows(q queryer, shell bool) ([]object, error) {
	return filteredProjectRows(q, shell, nil)
}

func filteredProjectRows(q queryer, shell bool, ids []any) ([]object, error) {
	query := "SELECT " + projectFields + " FROM projection_projects WHERE deleted_at IS NULL"
	var args []any
	if ids != nil {
		query += " AND project_id IN (SELECT value FROM json_each(?))"
		args = append(args, jsonValue(ids))
	}
	rows, err := objects(q, query+" ORDER BY created_at, project_id", args...)
	for _, p := range rows {
		if shell {
			delete(p, "deletedAt")
		} else {
			delete(p, "hasCustomTitle")
		}
	}
	return rows, err
}

func projectFrom(tx queryer, id string) (object, error) {
	var raw string
	e := tx.QueryRow("SELECT "+projectFields+" FROM projection_projects WHERE project_id=?", id).Scan(&raw)
	if e != nil {
		return nil, e
	}
	var p object
	e = json.Unmarshal([]byte(raw), &p)
	delete(p, "hasCustomTitle")
	return p, e
}
func str(m object, k string) string { v, _ := m[k].(string); return strings.TrimSpace(v) }

type workspaceDirectoryError struct{ path string }

func (e *workspaceDirectoryError) Error() string {
	return "Workspace root is not a directory: " + e.path
}

func normalizeDirectory(path string, create bool) (string, error) {
	if path == "" {
		return "", errors.New("missing workspace root")
	}
	path = expandHome(path)
	resolved, e := filepath.Abs(path)
	if e != nil {
		return "", e
	}
	st, e := os.Stat(resolved)
	if create && errors.Is(e, os.ErrNotExist) {
		if e = os.MkdirAll(resolved, 0755); e != nil {
			return "", e
		}
		st, e = os.Stat(resolved)
	}
	if e != nil {
		return "", e
	}
	if !st.IsDir() {
		return "", &workspaceDirectoryError{resolved}
	}
	return resolved, nil
}
func workspaceRootCause(path string, err error) object {
	var notDir *workspaceDirectoryError
	switch {
	case errors.As(err, &notDir):
		return namedCause("WorkspaceRootNotDirectoryError", err.Error(), nil)
	case errors.Is(err, os.ErrNotExist):
		return namedCause("WorkspaceRootNotExistsError", "Workspace root does not exist: "+path, nil)
	default:
		return nil
	}
}
func (s *Server) mutate(m object) (object, error) {
	m, decodeErr := decodeProjectMutation(m)
	if decodeErr != nil {
		return nil, decodeErr
	}
	return s.mutateDecoded(m)
}

func (s *Server) mutateDecoded(m object) (object, error) {
	if m["type"] == "project.delete" && m["force"] == true {
		if err := s.deleteProjectThreads(str(m, "commandId"), str(m, "projectId")); err != nil {
			return nil, err
		}
	}
	project, err := s.applyProjectMutation(m)
	if err == nil && m["type"] == "project.delete" && s.clones.actions != nil {
		_, _ = s.projectCloneAction(context.WithoutCancel(s.ctx), str(m, "projectId"), "discard")
	}
	return project, err
}
func (s *Server) applyProjectMutation(m object) (object, error) {
	id, cmd, op := str(m, "projectId"), str(m, "commandId"), str(m, "type")
	if id == "" || cmd == "" {
		return nil, errors.New("missing projectId or commandId")
	}
	s.projectMu.Lock()
	defer s.projectMu.Unlock()
	tx, e := s.db.Begin()
	if e != nil {
		return nil, e
	}
	defer tx.Rollback()
	receiptOp := op
	if op == "project.update" {
		receiptOp = "project.meta.update"
	}
	current, err := projectFrom(tx, id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if op != "project.create" && (current == nil || (op == "project.update" && current["deletedAt"] != nil)) {
		return nil, projectMissing(cmd, id)
	}
	if expected, repair := m["expectedMissingWorkspaceRoot"].(string); repair {
		old := rawString(current, "workspaceRoot")
		st, err := os.Stat(old)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, invalidProject(cmd, "Could not check the project directory: "+old)
		}
		if old != expected || err == nil && st.IsDir() {
			return nil, invalidProject(cmd, "The project directory is available. Reopen the thread and try again.")
		}
	}
	ts := now()
	p := object{"projectId": id}
	var event string
	root := str(m, "workspaceRoot")
	if root != "" {
		if e = rejectWSLProject(cmd, root); e != nil {
			return nil, e
		}
		create, _ := m["createWorkspaceRootIfMissing"].(bool)
		root, e = normalizeDirectory(root, create && op == "project.create")
		if e != nil {
			path := absDir(expandHome(rawString(m, "workspaceRoot")))
			cause := workspaceRootCause(path, e)
			if cause == nil {
				return nil, e
			}
			return nil, projectOperation(cmd, id, "normalize-workspace", cause)
		}
	}
	if root != "" && (op == "project.create" || root != rawString(current, "workspaceRoot")) && worktreeContainer(root) {
		return nil, invalidProject(cmd, root+" holds a repository's worktrees but is not a checkout itself. Add one of its worktrees as the project instead.")
	}
	if op == "project.create" {
		folders, err := normalizeProjectFolders(cmd, root, arrayField(m, "trackedFolders"), nil)
		if err != nil {
			return nil, err
		}
		m["trackedFolders"] = folders
	} else if op == "project.update" {
		if err = updateProjectFolders(m, current, root); err != nil {
			return nil, err
		}
	}
	rejection, err := projectCommandRejection(tx, current, m, receiptOp, root)
	if err != nil {
		return nil, err
	}
	if replayed, err := s.replayProjectCommand(tx, current, id, cmd, receiptOp, rejection != nil); replayed {
		if err != nil {
			return nil, err
		}
		s.enrichProject(current)
		return current, nil
	}
	if rejection != nil {
		return nil, rejectProjectCommand(tx, id, cmd, receiptOp, *rejection)
	}
	settingsChanges := projectSettingChanges(op, m)
	if e = s.checkProjectSettings(cmd, id, settingsChanges); e != nil {
		return nil, e
	}
	switch op {
	case "project.create":
		title := str(m, "title")
		if title == "" || root == "" {
			return nil, errors.New("project title and workspaceRoot are required")
		}
		scripts, ok := m["scripts"]
		if !ok {
			scripts = []any{}
		}
		folders := arrayField(m, "trackedFolders")
		_, e = tx.Exec(`INSERT INTO projection_projects(project_id,title,workspace_root,scripts_json,tracked_folders_json,created_at,updated_at) VALUES(?,?,?,?,?,?,?)`, id, title, root, jsonValue(scripts), jsonValue(folders), ts, ts)
		event = "project.created"
		p = object{"projectId": id, "title": title, "workspaceRoot": root, "defaultModelSelection": nil, "faviconPath": nil, "projectIcon": nil, "scripts": scripts, "createdAt": ts, "updatedAt": ts}
		if len(folders) > 0 {
			p["trackedFolders"] = folders
		}
	case "project.update":
		event = "project.meta-updated"
		p["updatedAt"] = ts
		cols := []string{"updated_at=?"}
		args := []any{ts}
		fields := map[string]string{"title": "title", "workspaceRoot": "workspace_root", "autoPull": "auto_pull", "projectIcon": "project_icon_json", "scripts": "scripts_json", "trackedFolders": "tracked_folders_json", "faviconPath": "favicon_path", "defaultThreadEnvMode": "default_thread_env_mode", "defaultModelSelection": "default_model_selection_json"}
		for k, col := range fields {
			v, ok := m[k]
			if !ok {
				continue
			}
			if k == "title" {
				v = str(m, k)
				if v == "" {
					return nil, errors.New("empty title")
				}
				cols = append(cols, "has_custom_title=1")
			}
			if k == "workspaceRoot" {
				v = root
				if root == "" {
					return nil, errors.New("empty workspaceRoot")
				}
			}
			p[k] = v
			if strings.HasSuffix(col, "_json") && v != nil {
				v = jsonValue(v)
			}
			cols = append(cols, col+"=?")
			args = append(args, v)
		}
		for k, col := range map[string]string{"pinned": "pinned_at", "archived": "archived_at"} {
			if b, ok := m[k].(bool); ok {
				key := k + "At"
				v := current[key]
				if !b {
					v = nil
				} else if v == nil {
					v = ts
				}
				p[key] = v
				cols = append(cols, col+"=?")
				args = append(args, v)
			}
		}
		_, e = tx.Exec("UPDATE projection_projects SET "+strings.Join(cols, ",")+" WHERE project_id=?", append(args, id)...)
	case "project.delete":
		var count int
		if e = tx.QueryRow("SELECT count(*) FROM orchestration_v2_projection_threads WHERE project_id=? AND deleted_at IS NULL", id).Scan(&count); e != nil {
			return nil, e
		}
		if count > 0 {
			return nil, mutationFailure(cmd, namedCause("ProjectNotEmptyError", "Project "+id+" is not empty.", nil))
		}
		_, e = tx.Exec("UPDATE projection_projects SET updated_at=?,deleted_at=? WHERE project_id=?", ts, ts, id)
		event = "project.deleted"
		p["deletedAt"] = ts
	default:
		return nil, errors.New("unknown project mutation")
	}
	if e != nil {
		cause := namedCause("ProjectStoreV2Error", "Project store operation 'apply' failed.", sqliteFailure(e))
		return nil, projectWriteFailure(cmd, id, cause)
	}
	if e = recordProjectEvent(tx, id, cmd, receiptOp, event, ts, p); e != nil {
		return nil, e
	}
	project, e := projectFrom(tx, id)
	if e != nil {
		return nil, e
	}
	if e = tx.Commit(); e != nil {
		return nil, e
	}
	if _, changed := m["faviconPath"]; changed || op != "project.update" || root != "" && root != rawString(current, "workspaceRoot") {
		s.identities.invalidate(rawString(current, "workspaceRoot"), rawString(project, "workspaceRoot"))
	}
	if _, changed := m["faviconPath"]; changed || root != "" {
		s.assets.favicons.invalidate(rawString(current, "workspaceRoot"))
		s.assets.favicons.invalidate(rawString(project, "workspaceRoot"))
		if op != "project.delete" {
			_, _ = s.faviconPath(rawString(project, "workspaceRoot"), "")
		}
	}
	s.signalStream("shell", false)
	if e = s.saveProjectSettings(id, op, settingsChanges); e != nil && op != "project.delete" {
		return nil, s.projectSettingsMutationError(cmd, id, e)
	}
	s.enrichProject(project)
	s.scheduleFolderSync(project)
	return project, nil
}

func (s *Server) checkProjectSettings(cmd, id string, changes object) error {
	if len(changes) == 0 || s.policy == nil || len(s.policy.settings) == 0 {
		return nil
	}
	patch := object{}
	for key, value := range changes {
		if value != nil {
			patch[key] = value
		}
	}
	err := s.checkManagedWrite(s.policy.managedSettings(), object{projectOverrides: object{id: patch}}, nil, nil)
	return s.projectSettingsMutationError(cmd, id, err)
}

func (s *Server) projectSettingsMutationError(cmd, id string, err error) error {
	var typed *rpcFailure
	if !errors.As(err, &typed) || typed.value["_tag"] != "ServerSettingsError" {
		return err
	}
	v := typed.value
	detail := "Server settings " + rawString(v, "operation") + " failed at " + s.settingsPath() + "."
	cause := namedCause("ServerSettingsError", detail, asObject(v["cause"]))
	message := "Project operation 'dispatch-project-command' failed for " + id + "."
	cause = namedCause("ProjectOperationError", message, namedCause("ProjectOperationError", message, cause))
	return &rpcFailure{object{"_tag": "ProjectMutationError", "commandId": cmd, "message": "Failed to mutate project.", "cause": cause}}
}

func recordProjectEvent(tx *sql.Tx, id, cmd, receiptOp, event, ts string, p object) error {
	result, e := tx.Exec(`INSERT INTO orchestration_events(event_id,aggregate_kind,stream_id,stream_version,event_type,occurred_at,command_id,correlation_id,actor_kind,payload_json,metadata_json,application_event_version)
 SELECT ?, 'project', ?, COALESCE(MAX(stream_version),-1)+1, ?,?,?,?,'client',?,'{}',2 FROM orchestration_events WHERE aggregate_kind='project' AND stream_id=?`, "event:command:"+cmd+":"+uuid.NewString(), id, event, ts, cmd, cmd, jsonValue(p), id)
	if e != nil {
		return projectWriteFailure(cmd, id, namedCause("EventStoreAppendEventsError", "Failed to append 1 agent orchestration event(s).", persistenceSQLCause("OrchestrationEventStore.appendProjectEvent:insert", e)))
	}
	seq, e := result.LastInsertId()
	if e != nil {
		return e
	}
	_, e = tx.Exec("INSERT INTO orchestration_command_receipts(command_id,aggregate_kind,aggregate_id,accepted_at,result_sequence,status,command_type) VALUES(?,'project',?,?,?,'accepted',?)", cmd, id, ts, seq, receiptOp)
	if e != nil {
		cause := namedCause("CommandReceiptStoreWriteError", "Failed to write orchestration V2 command receipt "+cmd+".", persistenceSQLCause("OrchestrationCommandReceiptRepository.insertIfAbsent:query", e))
		return projectWriteFailure(cmd, id, cause)
	}
	return nil
}
func readSingleJSON(w http.ResponseWriter, r *http.Request, value any) error {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := d.Decode(value); err != nil {
		return err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return errors.New("unexpected trailing JSON data")
	}
	return nil
}
func (s *Server) projectHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == "GET" || r.Method == "HEAD" {
		if _, ok := s.require(w, r, "orchestration:read"); !ok {
			return
		}
		v, e := s.projects(false)
		if e != nil {
			http.Error(w, "project snapshot failed", 500)
			return
		}
		response(w, 200, object{"projects": v, "updatedAt": now()})
		return
	}
	client, ok := s.require(w, r, "")
	if !ok {
		return
	}
	var m object
	if err := readSingleJSON(w, r, &m); err != nil {
		w.WriteHeader(400)
		return
	}
	m, decodeErr := decodeProjectMutation(m)
	if decodeErr != nil {
		w.WriteHeader(400)
		return
	}
	if !s.requireScope(w, client, "orchestration:operate") {
		return
	}
	if _, ok := m["scripts"]; ok {
		if !s.requireScope(w, client, "settings:write") {
			return
		}
	}
	start := time.Now()
	p, e := s.mutateDecoded(m)
	if e != nil {
		var failure *rpcFailure
		trace := s.trace.span("environment.projects.mutate", start, true, s.traceRPC, object{"environment.endpoint": "mutate"})
		if errors.As(e, &failure) {
			switch asObject(failure.value["cause"])["name"] {
			case "ProjectInvalidError", "ProjectNotFoundError", "ProjectConflictError", "ProjectNotEmptyError":
				response(w, 400, object{"_tag": "EnvironmentRequestInvalidError", "code": "invalid_request", "reason": "invalid_command", "traceId": trace})
				return
			}
		}
		response(w, 500, object{"_tag": "EnvironmentInternalError", "code": "internal_error", "reason": "project_mutation_failed", "traceId": trace})
		return
	}
	response(w, 200, p)
}
