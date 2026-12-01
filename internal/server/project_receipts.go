package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"

	"github.com/clipperhouse/uax29/v2/graphemes"
)

type projectRejection struct {
	Tag           string `json:"_tag"`
	CommandType   string `json:"commandType,omitempty"`
	Detail        string `json:"detail,omitempty"`
	ProjectID     string `json:"projectId,omitempty"`
	WorkspaceRoot string `json:"workspaceRoot,omitempty"`
	ConflictingID string `json:"conflictingProjectId,omitempty"`
}

func projectErrorCause(err error) object {
	var failure *rpcFailure
	if errors.As(err, &failure) {
		if nested := asObject(failure.value["cause"]); nested != nil {
			return nested
		}
	}
	return sqliteFailure(err)
}

func projectDispatchFailure(msg string, detail object) error {
	return &rpcFailure{object{"_tag": "OrchestrationDispatchCommandError", "message": msg, "cause": detail}}
}

func mutationFailure(cmd string, cause object) error {
	message := "Failed to mutate project."
	if cause["name"] == "ProjectInvalidError" || cause["name"] == "ProjectNotEmptyError" {
		message = rawString(cause, "message")
	}
	return &rpcFailure{object{"_tag": "ProjectMutationError", "commandId": cmd, "message": message, "cause": cause}}
}
func projectOperation(cmd, id, op string, reason any) error {
	cause := namedCause("ProjectOperationError", fmt.Sprintf("Project operation '%s' failed for %s.", op, id), nil)
	cause["cause"] = reason
	return mutationFailure(cmd, cause)
}
func projectWriteFailure(cmd, id string, cause object) error {
	return projectOperation(cmd, id, "dispatch-project-command", namedCause("EventSinkWriteError", "Failed to write 1 orchestration V2 event(s).", cause))
}
func projectMissing(cmd, id string) error {
	return mutationFailure(cmd, namedCause("ProjectNotFoundError", "Project "+id+" was not found.", nil))
}

func (r projectRejection) failure(cmd, id string) error {
	switch r.Tag {
	case "ProjectCommandInvariantError":
		return invalidProject(cmd, r.Detail)
	case "ProjectCommandMissingProjectError":
		return projectMissing(cmd, id)
	case "ProjectWorkspaceConflictError":
		return mutationFailure(cmd, namedCause("ProjectConflictError", fmt.Sprintf("Workspace %s already belongs to project %s.", r.WorkspaceRoot, r.ConflictingID), nil))
	}
	return projectOperation(cmd, id, "dispatch-project-command", "The command was previously rejected.")
}

var scriptIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,23}$`)

func projectCommandRejection(tx *sql.Tx, current, m object, op, root string) (*projectRejection, error) {
	id := rawString(m, "projectId")
	invalid := func(detail string) *projectRejection {
		return &projectRejection{Tag: "ProjectCommandInvariantError", CommandType: op, Detail: detail}
	}
	switch op {
	case "project.create":
		if current != nil {
			return invalid(fmt.Sprintf("Project '%s' already exists and cannot be created twice.", id)), nil
		}
	case "project.meta.update":
		if icon := asObject(m["projectIcon"]); icon["kind"] == "monogram" {
			letters := graphemes.FromString(rawString(icon, "text"))
			if letters.Next() && letters.Next() && letters.Next() {
				return invalid("Project monograms must contain at most two characters."), nil
			}
		}
		if scripts := arrayField(m, "scripts"); len(scripts) > 0 {
			known := map[string]bool{}
			for _, v := range arrayField(current, "scripts") {
				known[rawString(asObject(v), "id")] = true
			}
			for _, v := range scripts {
				key := rawString(asObject(v), "id")
				if !known[key] && !scriptIDPattern.MatchString(key) {
					return invalid(fmt.Sprintf("Script IDs must be 1-24 lowercase letters, digits or hyphens, starting with a letter or digit (got %d characters).", jsLength(key))), nil
				}
			}
		}
	case "project.delete":
		if current["deletedAt"] != nil {
			return &projectRejection{Tag: "ProjectCommandMissingProjectError", CommandType: op, ProjectID: id}, nil
		}
	}
	if root != "" {
		var owner string
		err := tx.QueryRow("SELECT project_id FROM projection_projects WHERE workspace_root=? AND project_id!=? AND deleted_at IS NULL ORDER BY created_at,project_id LIMIT 1", root, id).Scan(&owner)
		if err == nil {
			return &projectRejection{Tag: "ProjectWorkspaceConflictError", WorkspaceRoot: root, ConflictingID: owner}, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	return nil, nil
}

func rejectProjectCommand(tx *sql.Tx, id, cmd, op string, rejection projectRejection) error {
	_, err := tx.Exec(`INSERT INTO orchestration_command_receipts(command_id,aggregate_kind,aggregate_id,accepted_at,result_sequence,status,command_type,error)
		SELECT ?,'project',?,?,coalesce(max(sequence),0),'rejected',?,? FROM orchestration_events WHERE aggregate_kind='project' OR (application_event_version=2 AND aggregate_kind='thread')`, cmd, id, now(), op, jsonValue(rejection))
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	return rejection.failure(cmd, id)
}

func (s *Server) replayProjectCommand(tx *sql.Tx, current object, id, cmd, op string, rejected bool) (bool, error) {
	var kind, oldID, oldOp, status string
	var reason sql.NullString
	err := tx.QueryRow("SELECT aggregate_kind,aggregate_id,command_type,status,error FROM orchestration_command_receipts WHERE command_id=?", cmd).Scan(&kind, &oldID, &oldOp, &status, &reason)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	if kind != "project" {
		msg := "Command " + cmd + " was already used by a thread command."
		count := 1
		if rejected {
			count = 0
		}
		cause := namedCause("EventSinkWriteError", fmt.Sprintf("Failed to write %d orchestration V2 event(s).", count), nil)
		cause["cause"] = msg
		return true, projectOperation(cmd, id, "dispatch-project-command", cause)
	}
	if id != oldID || op != oldOp {
		return true, projectOperation(cmd, id, "dispatch-project-command", fmt.Sprintf("Command %s was already used by %s for %s.", cmd, oldOp, oldID))
	}
	if status != "accepted" {
		var rejection projectRejection
		if json.Unmarshal([]byte(reason.String), &rejection) != nil {
			return true, projectOperation(cmd, id, "dispatch-project-command", reason.String)
		}
		return true, rejection.failure(cmd, id)
	}
	if current == nil {
		return true, projectOperation(cmd, id, "read-project", "The accepted project command did not produce a project row.")
	}
	s.scheduleFolderSync(current)
	return true, nil
}
