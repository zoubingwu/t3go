package server

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"sync"
)

//go:embed mcp_thread_force_stop_tool.json
var forceStopJSON []byte

//go:embed mcp_thread_group_tool.json
var groupJSON []byte

var forceStopTool = embeddedThreadTool(forceStopJSON)
var groupTool = embeddedThreadTool(groupJSON)

func embeddedThreadTool(data []byte) func() object {
	return sync.OnceValue(func() object {
		var tool object
		if err := json.Unmarshal(data, &tool); err != nil {
			panic(err)
		}
		return tool
	})
}

func (s *Server) mcpForceStop(ctx context.Context, caller mcpCaller, args object) object {
	if caller.thread != "" {
		return mcpToolFailure("capability_denied", "Force stop requires an external MCP client.")
	}
	_, limits, refusal := s.mcpLinkCaller(ctx, caller, true)
	if refusal != nil {
		return mcpQueueError(refusal)
	}
	id := rawString(args, "threadId")
	if _, failure := s.mcpThreadTarget(caller, limits, id, true); failure != nil {
		return failure
	}
	result, err := s.forceStopAs(ctx, args, &limits)
	if err == nil {
		return mcpToolResult(orderedIdentityJSON(result, "outcome", "sharedWithThreadIds"))
	}
	var denied *mcpRefusal
	if errors.As(err, &denied) {
		return mcpQueueError(denied)
	}
	var failure *rpcFailure
	if errors.As(err, &failure) && failure.value["reason"] == "superseded" {
		return mcpToolFailure("thread_not_interruptible", "A new turn started, so nothing was force stopped.")
	}
	return mcpToolFailure("orchestration_error", "Unable to force stop thread "+id+".")
}
