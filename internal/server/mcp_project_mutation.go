package server

import (
	"context"
	"maps"
	"strings"

	"github.com/google/uuid"
)

func isMcpProjectMutation(name string) bool {
	return name == "t3_project_create" || name == "t3_project_update" || name == "t3_project_delete"
}

func mcpProjectMutationFailure(err error) object {
	cause := projectErrorCause(err)
	var message string
	switch cause["name"] {
	case "ProjectInvalidError":
		message = rawString(cause, "message")
	case "ProjectConflictError":
		message = "The workspace is already registered to a project."
	case "ProjectNotFoundError":
		message = "The project was not found."
	case "ProjectNotEmptyError":
		message = "The project is not empty; force=true is required to delete it."
	default:
		return mcpToolFailure("orchestration_error", "The operation could not be completed.")
	}
	return mcpToolFailure("invalid_request", message)
}

func (s *Server) mcpProjectMutation(ctx context.Context, caller mcpCaller, name string, args object) object {
	create := name == "t3_project_create"
	if failure := s.checkEnvironmentWrite(ctx, caller, create); failure != nil {
		return failure
	}
	var p object
	var err error
	if create && args["workspaceRoot"] == nil {
		for _, key := range []string{"scripts", "trackedFolders", "createWorkspaceRootIfMissing", "defaultModelSelection"} {
			if _, present := args[key]; present {
				return mcpToolFailure("invalid_request", "A project started from its title takes only a title; set scripts or defaultModelSelection afterwards with t3_project_update.")
			}
		}
		created, e := s.createNamedProject(ctx, str(args, "title"))
		if e != nil {
			return mcpToolFailure("orchestration_error", e.Error())
		}
		p, err = projectFrom(s.db, str(created, "projectId"))
		if err == nil {
			if detail, ok := created["commitError"]; ok {
				p["commitError"] = detail
			}
		}
	} else {
		m := maps.Clone(args)
		m["type"] = "project." + strings.TrimPrefix(name, "t3_project_")
		m["commandId"] = "mcp:" + uuid.NewString()
		if create {
			if m["defaultModelSelection"] != nil {
				return mcpToolFailure("invalid_request", "Creating a project does not set its default model; set defaultModelSelection afterwards with t3_project_update.")
			}
			m["projectId"] = m["commandId"]
		}
		if name == "t3_project_delete" {
			root, e := s.scratchRoot()
			if e == nil {
				if owner, _ := s.projectOwnerAt(root); owner == m["projectId"] {
					return mcpToolFailure("invalid_request", `"No project" is the built-in scratch project and cannot be deleted through MCP. The user can remove it in Settings.`)
				}
			}
		}
		p, err = s.mutateDecoded(m)
	}
	if err != nil {
		return mcpProjectMutationFailure(err)
	}
	if name == "t3_project_delete" {
		return mcpToolResult(mcpProjectFields(p))
	}
	settings, err := readSettingsData(s.settingsPath())
	if err != nil {
		if create {
			return mcpToolResult(mcpProjectFields(p))
		}
		return mcpToolFailure("orchestration_error", "The operation could not be completed.")
	}
	return mcpToolResult(mcpSavedProjectRow(settings, p))
}
