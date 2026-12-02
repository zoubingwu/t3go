package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"t3go/internal/workflows"
)

func (s *Server) workflowProjectID(ctx context.Context, project string) (string, error) {
	if !strings.HasPrefix(project, "/") && !winDrive.MatchString(project) {
		return project, nil
	}
	root, err := normalizeDirectory(strings.TrimSpace(project), false)
	if err != nil {
		return "", errors.New("Could not read the project: Project operation 'normalize-workspace' failed.")
	}
	var id string
	err = s.exportReaders.QueryRowContext(ctx, "SELECT project_id FROM projection_projects WHERE workspace_root=? AND deleted_at IS NULL ORDER BY created_at,project_id LIMIT 1", root).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errors.New("No project is registered at " + project + ".")
	}
	if err != nil {
		return "", errors.New("Could not read the project: Project operation 'list-projects' failed.")
	}
	return id, nil
}

func (s *Server) listWorkflowPulls(ctx context.Context, query object) ([]any, error) {
	project, err := s.workflowProjectID(ctx, rawString(query, "project"))
	if err != nil {
		return nil, err
	}
	input := object{"projectId": project, "state": "open"}
	for _, key := range []string{"state", "query", "limit"} {
		if v, ok := query[key]; ok {
			input[key] = v
		}
	}
	result, err := s.pullList(ctx, input)
	if err != nil {
		return nil, errors.New("Could not list pull requests: " + mcpPullErrorMessage(err))
	}
	entries, failures := arrayField(result, "entries"), arrayField(result, "errors")
	if len(entries) == 0 && len(failures) > 0 {
		return nil, errors.New("Could not list pull requests: " + rawString(asObject(failures[0]), "message"))
	}
	return entries, nil
}

func (s *Server) workflowPullListOperation(ctx context.Context, op workflows.Operation) (any, error) {
	var query object
	if err := json.Unmarshal(op.Value, &query); err != nil {
		return nil, err
	}
	rows, err := s.listWorkflowPulls(ctx, query)
	if err != nil {
		return object{"failure": err.Error()}, nil
	}
	return rows, nil
}
