package server

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"sync"
)

//go:embed mcp_worktree_status_tool.json
var mcpWorktreeStatusSchema []byte

var worktreeThreadTools = sync.OnceValue(func() []object {
	var tools []object
	for _, schema := range [][]byte{mcpWorktreeHandoffSchema, mcpWorktreeStatusSchema} {
		var tool object
		if err := json.Unmarshal(schema, &tool); err != nil {
			panic(err)
		}
		tools = append(tools, tool)
	}
	return tools
})

func worktreeStatusFailure(code, msg string) object {
	return mcpTextError(orderedIdentityJSON(object{"_tag": "WorktreeMcpFailure", "code": code, "message": msg}, "_tag", "code", "message"))
}

func (s *Server) mcpWorktreeStatus(ctx context.Context, caller mcpCaller) object {
	id := caller.thread
	thread, err := s.mcpCallingThread(ctx, id)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (thread == nil || thread["deletedAt"] != nil) {
		return worktreeStatusFailure("thread_not_found", "Thread '"+id+"' was not found.")
	}
	if err != nil {
		return worktreeStatusFailure("operation_failed", "Unable to read thread "+id+": "+err.Error())
	}
	projectID := rawString(thread, "projectId")
	p, err := projectFrom(s.exportReaders, projectID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && p["deletedAt"] != nil {
		return worktreeStatusFailure("project_not_found", "Project '"+projectID+"' was not found for thread '"+id+"'.")
	}
	if err != nil {
		return worktreeStatusFailure("operation_failed", "Unable to read project "+projectID+": "+err.Error())
	}
	settings, err := s.settings()
	if err != nil {
		return worktreeStatusFailure("operation_failed", "Unable to read server settings: "+err.Error())
	}
	result := object{"attached": thread["worktreePath"] != nil, "worktreePath": thread["worktreePath"], "branch": thread["branch"], "projectWorkspaceRoot": p["workspaceRoot"], "defaultStartFromOrigin": taskStartsFromOrigin(settings, projectID)}
	return mcpToolResult(orderedIdentityJSON(result, "attached", "worktreePath", "branch", "projectWorkspaceRoot", "defaultStartFromOrigin"))
}
