package server

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
)

func mcpPullListCursor(value string) (object, bool) {
	codec := base64.RawURLEncoding
	if strings.HasSuffix(value, "=") {
		codec = base64.URLEncoding
	}
	raw, err := codec.DecodeString(value)
	var decoded object
	if err != nil || json.Unmarshal(raw, &decoded) != nil || decoded == nil {
		return nil, false
	}
	result := object{}
	for _, f := range policyFields(raw) {
		name := strings.Trim(f.name, jsWhitespace)
		text, ok := decoded[f.name].(string)
		text = strings.Trim(text, jsWhitespace)
		if name == "" || !ok || text == "" || jsLength(text) > 4096 {
			return nil, false
		}
		result[name] = text
	}
	return result, true
}

func (s *Server) mcpReadForgeThread(ctx context.Context, caller mcpCaller) (object, object) {
	return s.readMcpForgeTargetThread(ctx, caller, caller.thread, "Could not read this thread's project.")
}

func (s *Server) readMcpForgeTargetThread(ctx context.Context, caller mcpCaller, id, readFailure string) (object, object) {
	if id == "" {
		return nil, mcpTaggedError("PullRequestThreadRequiredError", "Pass threadId: this MCP client is not running inside a T3 thread.")
	}
	thread, err := s.mcpCallingThread(ctx, id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, mcpTextError(readFailure)
	}
	if thread == nil || thread["deletedAt"] != nil {
		owner := thread
		if caller.thread != id {
			owner = nil
			if caller.thread != "" {
				owner, _ = threadRow(s.exportReaders, caller.thread)
			}
		}
		link := caller.queueLimits(owner).link
		showLinks := caller.Peer != 1 && (link == nil || link["access"] == "full-access")
		hint := s.missingThreadMessage(s.exportReaders, id, "Thread "+id+" was not found.", showLinks)
		return nil, mcpTextError(hint)
	}
	return thread, nil
}

func (s *Server) mcpPullList(ctx context.Context, args object, caller mcpCaller) object {
	thread, failure := s.mcpReadForgeThread(ctx, caller)
	if failure != nil {
		return failure
	}
	input := object{"projectId": thread["projectId"], "state": "open", "involvement": "all", "limit": float64(30)}
	for _, key := range []string{"state", "involvement", "limit"} {
		if args[key] != nil {
			input[key] = args[key]
		}
	}
	if q := str(args, "query"); q != "" {
		input["query"] = q
	}
	if cursor := str(args, "cursor"); cursor != "" {
		decoded, ok := mcpPullListCursor(cursor)
		if !ok {
			return mcpTaggedError("PullRequestCursorInvalidError", "This cursor is not from this tool. Pass a nextCursor from its last result.")
		}
		input["cursors"] = decoded
	}
	list, err := s.pullList(ctx, input)
	if err != nil {
		return mcpPullFailure(err)
	}
	entries := arrayField(list, "entries")
	if failures := arrayField(list, "errors"); len(entries) == 0 && len(failures) > 0 {
		return mcpTextError(str(asObject(failures[0]), "message"))
	}
	keys := strings.Fields("number title url author headBranch baseBranch state isDraft reviewDecision checksState updatedAt")
	rows := make([]json.RawMessage, len(entries))
	for i, raw := range entries {
		entry := asObject(raw)
		row := object{}
		for _, k := range keys {
			row[k] = entry[k]
		}
		row["author"] = asObject(entry["author"])["login"]
		rows[i] = json.RawMessage(orderedIdentityJSON(row, keys...))
	}
	out := object{"pullRequests": rows, "truncated": list["truncated"], "nextCursor": nil}
	if next := asObject(list["nextCursors"]); len(next) > 0 {
		out["nextCursor"] = base64.RawURLEncoding.EncodeToString([]byte(jsJSON(next)))
	}
	return mcpToolResult(orderedIdentityJSON(out, "pullRequests", "truncated", "nextCursor"))
}
