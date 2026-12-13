package server

import (
	"cmp"
	"context"
	"database/sql"
	_ "embed"
	"strings"

	"github.com/google/uuid"
)

//go:embed mcp_thread_organize_tool.json
var mcpThreadOrganizeSchema []byte

func (s *Server) mcpThreadOrganize(ctx context.Context, caller mcpCaller, args object) object {
	parent, limits, refusal := s.mcpLinkCaller(ctx, caller, true)
	if refusal != nil {
		return mcpQueueError(refusal)
	}
	id := cmp.Or(rawString(args, "threadId"), caller.thread)
	target, failure := s.mcpThreadTarget(caller, limits, id, true)
	if failure != nil {
		return failure
	}
	action := rawString(args, "action")
	cmd := object{"type": "thread." + action, "threadId": id, "commandId": "mcp:" + uuid.NewString()}
	switch action {
	case "group", "ungroup":
		cmd["type"], cmd["group"] = "thread.group.set", nil
		if action == "group" {
			group := asObject(args["group"])
			if group == nil {
				return mcpToolFailure("invalid_request", "group requires `group` with an id and name.")
			}
			current := asObject(target["group"])
			if current != nil && current["id"] != group["id"] {
				return mcpToolFailure("invalid_request", "Thread is already in the group "+jsJSON(current["name"])+" ("+rawString(current, "id")+"). Use ungroup first to move it.")
			}
			cmd["group"], cmd["expectedGroup"] = group, target["group"]
		}
	case "settle":
		if run := rawString(parent, "activeRunId"); id == caller.thread && run != "" {
			requested := now()
			s.jobs.Go(func() { s.settleAfterAgentRun(id, run, requested) })
			return mcpToolResult(jsJSON(object{"settlesWhenTurnEnds": true}))
		}
	case "pin":
		if key := s.topPinKey(ctx); key != "" {
			cmd["orderKey"] = key
		}
	case "snooze":
		if args["snoozedUntil"] == nil {
			return mcpToolFailure("invalid_request", "snooze requires snoozedUntil.")
		}
		cmd["snoozedUntil"] = args["snoozedUntil"]
	case "unsnooze", "unsettle":
		cmd["reason"] = "user"
	case "mark_unread":
		cmd["type"] = "thread.mark-unread"
	}
	var result object
	var err error
	if action == "archive" || action == "unarchive" {
		result, err = s.dispatchThreadCascade(cmd, &limits)
	} else {
		result, err = s.changeThreadAs(cmd, &limits)
	}
	if err != nil {
		return mcpQueueError(mcpThreadDispatchError(err))
	}
	return mcpToolResult(orderedIdentityJSON(result, "sequence"))
}

// The top pin sorts halfway between the open lower bound and the smallest existing key.
func (s *Server) topPinKey(ctx context.Context) string {
	var first sql.NullString
	err := s.exportReaders.QueryRowContext(ctx, `SELECT min(json_extract(payload_json,'$.pinOrderKey')) FROM orchestration_v2_projection_threads WHERE deleted_at IS NULL AND archived_at IS NULL AND json_extract(payload_json,'$.pinnedAt') IS NOT NULL`).Scan(&first)
	if err != nil {
		return ""
	}
	if first.String == "" {
		return "n"
	}
	key := strings.TrimPrefix(first.String, "0")
	if key == "" || strings.Trim(key, "abcdefghijklmnopqrstuvwxyz") != "" || strings.HasSuffix(key, "a") {
		return ""
	}
	suffix := strings.TrimLeft(key, "a")
	prefix := first.String[:len(first.String)-len(suffix)]
	if suffix == "b" {
		return prefix + "an"
	}
	if suffix[0] == 'b' {
		return prefix + "b"
	}
	return prefix + string('a'+(suffix[0]-'a'+1)/2)
}
