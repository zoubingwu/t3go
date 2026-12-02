package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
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

func (s *Server) listWorkflowItems(ctx context.Context, issues bool, query object) ([]any, error) {
	project, err := s.workflowProjectID(ctx, rawString(query, "project"))
	if err != nil {
		return nil, err
	}
	input := object{"projectId": project, "state": "open"}
	fields := []string{"state", "query", "limit"}
	list := s.pullList
	what := "Could not list pull requests: "
	if issues {
		list = s.listIssues
		fields = append(fields, "labels", "assignee", "sort")
		what = "Could not list issues: "
	}
	for _, key := range fields {
		if v, ok := query[key]; ok {
			input[key] = v
		}
	}
	result, err := list(ctx, input)
	if err != nil {
		if issues {
			return nil, workflowIssueError(what, err)
		}
		return nil, errors.New(what + workflowPullErrorText(err))
	}
	entries, failures := arrayField(result, "entries"), arrayField(result, "errors")
	if len(entries) == 0 && len(failures) > 0 {
		return nil, errors.New(what + rawString(asObject(failures[0]), "message"))
	}
	return entries, nil
}

func workflowPullErrorText(err error) string {
	var failure *rpcFailure
	if !errors.As(err, &failure) {
		return err.Error()
	}
	v := failure.value
	if v["_tag"] == "PullRequestUnavailableError" && v["requirement"] == nil {
		switch v["reason"] {
		case "cli-missing":
			return "The tool this host is read through is not installed or set up."
		case "cli-unauthenticated":
			return "This host has no working credentials."
		case "repository-without-project":
			if host, ok := v["host"].(string); ok {
				return "No project in T3 Code is on " + host + ". Add any " + host + " project to read its change requests."
			}
			repo, ok := v["repository"].(string)
			if !ok {
				repo = "This repository"
			}
			return repo + " is not a project in T3 Code. Add it as a project to read its change requests."
		}
	}
	return mcpPullErrorMessage(err)
}

func (s *Server) workflowPullAddress(ctx context.Context, address object) (object, error) {
	if project, ok := address["project"].(string); ok {
		u := rawString(address, "url")
		target, ok := parseLinkedPullURL(u)
		if !ok {
			return nil, fmt.Errorf("%s is not a pull request address.", u)
		}
		id, err := s.workflowProjectID(ctx, project)
		if err != nil {
			return nil, err
		}
		return object{"projectId": id, "host": target.key.host, "repository": target.key.repository, "number": target.key.number}, nil
	}
	if _, ok := address["number"].(float64); !ok {
		return nil, errors.New("A pull request address needs a numeric pull request number.")
	}
	return object{"projectId": address["projectId"], "host": address["host"], "repository": address["repository"], "number": address["number"]}, nil
}

func (s *Server) workflowPullStep(ctx context.Context, id, step, method string, args object) (any, error) {

	address := asObject(args["address"])
	ref, err := s.workflowPullAddress(ctx, address)
	if err != nil {
		return nil, err
	}
	var result any
	var operation string
	seen := object{"title": address["title"], "url": address["url"]}
	switch method {
	case "pulls.read":
		operation = "read"
		ref["allowStale"] = false
		var detail object
		detail, err = s.pullDetail(ctx, ref)
		result, seen = detail, detail
	case "pulls.comment":
		operation = "comment on"
		ref["body"] = args["body"]
		_, err = s.mutatePullDiscussion(ctx, "comment", ref)
	case "pulls.act":
		operation = rawString(args, "action")
		ref["action"] = operation
		if method, ok := args["mergeMethod"]; ok {
			ref["mergeMethod"] = method
		}
		_, err = s.mutatePullDiscussion(ctx, "runAction", ref)
	default:
		return nil, fmt.Errorf("unknown workflow pull request operation %q", method)
	}
	if err != nil {
		return nil, errors.New("Could not " + operation + " the pull request: " + workflowPullErrorText(err))
	}
	reference := workflowPullReference(ref)
	reference["title"], reference["url"], reference["state"] = seen["title"], seen["url"], seen["state"]
	s.noteWorkflowStepReference(ctx, id, step, reference)
	return result, nil
}

func (s *Server) workflowForgeOperation(ctx context.Context, id string, op workflows.Operation) (any, error) {
	var args object
	if err := json.Unmarshal(op.Value, &args); err != nil {
		return nil, err
	}
	var result any
	var err error
	if op.Method == "issues.list" || op.Method == "pulls.list" {
		result, err = s.listWorkflowItems(ctx, op.Method == "issues.list", args)
	} else if strings.HasPrefix(op.Method, "issues.") {
		result, err = s.workflowIssueStep(ctx, id, op.Name, strings.TrimPrefix(op.Method, "issues."), args)
	} else {
		result, err = s.workflowPullStep(ctx, id, op.Name, op.Method, args)
	}
	if err != nil {
		return object{"failure": err.Error()}, nil
	}
	return result, nil
}
