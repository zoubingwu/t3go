package server

import (
	"cmp"
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
)

//go:embed mcp_thread_update_tool.json
var mcpThreadUpdateSchema []byte

func (s *Server) mcpThreadUpdate(ctx context.Context, caller mcpCaller, args object) object {
	_, limits, refusal := s.mcpLinkCaller(ctx, caller, true)
	if refusal != nil {
		return mcpQueueError(refusal)
	}
	id := cmp.Or(rawString(args, "threadId"), caller.thread)
	_, failure := s.mcpThreadTarget(caller, limits, id, true)
	if failure != nil {
		return failure
	}
	action := rawString(args, "action")
	command := "command" + mcpCommandSuffix(caller, "thread-update:"+launchIDPart(id)+":"+action, args)
	input := object{"threadId": id, "type": "thread.metadata.update", "commandId": command}
	if action == "rename" {
		input["title"] = args["title"]
	} else {
		input["regenerateTitle"] = true
	}
	result, err := s.changeThreadAs(input, &limits)
	if err != nil {
		return mcpQueueError(mcpThreadDispatchError(err))
	}
	var data []byte
	var thread object
	err = s.exportReaders.QueryRowContext(ctx, `SELECT payload_json FROM orchestration_events WHERE command_id=? AND stream_id=? AND event_type='thread.metadata-updated' ORDER BY sequence LIMIT 1`, command, id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		thread, err = threadRow(s.exportReaders, id)
	} else if err == nil {
		err = json.Unmarshal(data, &thread)
	}
	if err != nil {
		return mcpQueueError(err)
	}
	out := object{"threadId": id, "action": action, "commandId": command, "sequence": result["sequence"], "title": thread["title"], "titleRegeneration": thread["titleRegeneration"], "linkedPullRequest": thread["linkedPullRequest"], "updatedAt": thread["updatedAt"]}
	return mcpToolResult(orderedIdentityJSON(out, "threadId", "action", "commandId", "sequence", "title", "titleRegeneration", "linkedPullRequest", "updatedAt"))
}
