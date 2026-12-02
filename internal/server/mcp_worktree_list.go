package server

import (
	"cmp"
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"os"
)

//go:embed mcp_worktree_list_tool.json
var mcpWorktreeListSchema []byte

func (s *Server) mcpWorktreeList(ctx context.Context, caller mcpCaller, args object) object {
	parent, limits, refusal := s.mcpLinkCaller(ctx, caller, false)
	if refusal != nil {
		return mcpQueueError(refusal)
	}
	id := cmp.Or(rawString(args, "threadId"), caller.thread)
	if id == "" {
		return mcpToolFailure("target_required", "Pass threadId: this MCP client is not running inside a T3 thread.")
	}
	thread := parent
	if thread == nil || caller.thread != id {
		if err := s.ensureLegacyTranscript(id); err != nil {
			return mcpQueueError(err)
		}
		var err error
		thread, err = threadRow(s.exportReaders, id)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return mcpQueueError(err)
		}
	}
	if thread == nil || thread["deletedAt"] != nil {
		hints := s.linksEnabled() && caller.Peer != 1 && (limits.link == nil || limits.link["access"] == "full-access")
		return s.mcpMissingThread(s.exportReaders, id, "The thread was not found.", hints)
	}
	project, err := projectFrom(s.exportReaders, rawString(thread, "projectId"))
	if errors.Is(err, sql.ErrNoRows) || err == nil && project["deletedAt"] != nil {
		return mcpToolFailure("invalid_request", "The project was not found.")
	}
	if err != nil {
		return mcpQueueError(err)
	}
	cwd := rawString(thread, "worktreePath")
	if _, err := os.Stat(cwd); err != nil {
		cwd = rawString(project, "workspaceRoot")
	}
	args["cwd"] = cwd
	input, err := parseGitInput("vcs.listRefs", args)
	if err != nil {
		return mcpQueueError(err)
	}
	refs, err := s.gitBranchCall(ctx, "vcs.listRefs", input)
	if err != nil {
		return mcpQueueError(err)
	}
	// The Git RPC returns typed refs. MCP serializes the same page in its published field order.
	data, err := json.Marshal(refs)
	if err != nil {
		return mcpQueueError(err)
	}
	var page object
	if err := json.Unmarshal(data, &page); err != nil {
		return mcpQueueError(err)
	}
	return mcpToolResult(mcpResultJSON(storageContracts.Roots["peer-result:t3_worktree_list"], page))
}
