package server

import (
	"context"
	"maps"
	"strings"
)

func (s *Server) mcpRespondPull(ctx context.Context, target mcpPullTarget, args object) object {
	ref := maps.Clone(target.ref)
	thread := strings.Trim(rawString(args, "reviewThreadId"), jsWhitespace)
	replied := args["body"] != nil
	if thread != "" {
		ref["threadId"] = thread
	}
	if replied {
		ref["body"] = strings.Trim(rawString(args, "body"), jsWhitespace)
		op := "comment"
		if thread != "" {
			op = "replyToThread"
		}
		if _, err := s.mutatePullDiscussion(ctx, op, ref); err != nil {
			return mcpPullFailure(err)
		}
	}
	if resolved, ok := args["resolved"].(bool); ok {
		ref["resolved"] = resolved
		if _, err := s.mutatePullDiscussion(ctx, "setThreadResolution", ref); err != nil {
			if replied {
				return mcpTextError("The reply was posted, but setting resolved failed: " + mcpPullErrorMessage(err) + " Retry without body.")
			}
			return mcpPullFailure(err)
		}
	}
	result := target.identity()
	result["replied"], result["resolved"] = replied, args["resolved"]
	return mcpToolResult(orderedIdentityJSON(result, "host", "repository", "number", "url", "replied", "resolved"))
}
