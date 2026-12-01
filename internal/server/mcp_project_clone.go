package server

import (
	"context"
	"encoding/json"
	"errors"
)

func (s *Server) mcpProjectClone(ctx context.Context, caller mcpCaller, args object) object {
	if failure := s.checkEnvironmentWrite(ctx, caller, true); failure != nil {
		return failure
	}
	result, err := s.cloneRepository(ctx, args, 0)
	if err != nil {
		var failure *rpcFailure
		if errors.As(err, &failure) {
			return mcpToolFailure("orchestration_error", rawString(failure.value, "detail"))
		}
		return mcpToolFailure("orchestration_error", "The operation could not be completed.")
	}
	if repo := asObject(result["repository"]); repo != nil {
		result["repository"] = json.RawMessage(orderedIdentityJSON(repo, "provider", "nameWithOwner", "url", "sshUrl"))
	}
	return mcpToolResult(orderedIdentityJSON(result, "cwd", "remoteUrl", "repository"))
}
