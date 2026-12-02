package server

import (
	"cmp"
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
)

//go:embed mcp_thread_transfer_tool.json
var mcpThreadTransferSchema []byte

func (s *Server) mcpThreadTarget(caller mcpCaller, limits queueCaller, id string, write bool) (object, object) {
	if id == "" {
		return nil, mcpToolFailure("target_required", "Pass threadId: this MCP client is not running inside a T3 thread.")
	}
	t, err := threadRow(s.exportReaders, id)
	if errors.Is(err, sql.ErrNoRows) || err == nil && t["deletedAt"] != nil {
		return nil, s.missingMcpThreadTarget(caller, limits, id)
	}
	if err != nil {
		return nil, mcpQueueError(err)
	}
	if write && id != caller.thread {
		if err := limits.permit(t, false); err != nil {
			return nil, mcpQueueError(err)
		}
	}
	return t, nil
}

func (s *Server) missingMcpThreadTarget(caller mcpCaller, limits queueCaller, id string) object {
	showLinks := s.linksEnabled() && caller.Peer != 1 && (limits.link == nil || limits.link["access"] == "full-access")
	return s.mcpMissingThread(s.exportReaders, id, "The thread was not found.", showLinks)
}

func (s *Server) mcpTransferStatus(ctx context.Context, id string) object {
	rows, err := s.exportReaders.QueryContext(ctx, `SELECT context_transfer_id,source_thread_id,target_thread_id,status
 FROM orchestration_v2_projection_context_transfers WHERE source_thread_id=?1 OR target_thread_id=?1 ORDER BY rowid`, id)
	if err != nil {
		return mcpQueueError(err)
	}
	defer rows.Close()
	transfers := []json.RawMessage{}
	for rows.Next() {
		var transfer, source, target, status string
		if err := rows.Scan(&transfer, &source, &target, &status); err != nil {
			return mcpQueueError(err)
		}
		row := object{"id": transfer, "sourceThreadId": source, "targetThreadId": target, "status": status}
		transfers = append(transfers, json.RawMessage(orderedIdentityJSON(row, "id", "sourceThreadId", "targetThreadId", "status")))
	}
	if err := rows.Err(); err != nil {
		return mcpQueueError(err)
	}
	return mcpToolResult(jsJSON(object{"transfers": transfers}))
}

func (s *Server) mcpThreadTransfer(ctx context.Context, caller mcpCaller, args object) object {
	action := rawString(args, "action")
	_, limits, refusal := s.mcpLinkCaller(ctx, caller, action != "status")
	if refusal != nil {
		return mcpQueueError(refusal)
	}
	source := cmp.Or(rawString(args, "threadId"), caller.thread)
	if _, failure := s.mcpThreadTarget(caller, limits, source, action != "status"); failure != nil {
		return failure
	}
	if action == "status" {
		return s.mcpTransferStatus(ctx, source)
	}
	target := rawString(args, "targetThreadId")
	if target != "" && target != source {
		t, err := threadRow(s.exportReaders, target)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return mcpQueueError(err)
		}
		if t != nil && t["deletedAt"] == nil {
			if err = limits.permit(t, false); err != nil {
				return mcpQueueError(err)
			}
		} else if action == "merge_back" {
			return s.missingMcpThreadTarget(caller, limits, target)
		}
	}
	point := asObject(args["sourcePoint"])
	if point == nil {
		point = object{"type": "latest_stable"}
	}
	command := "mcp:" + uuid.NewString()
	cmd := object{"commandId": command, "sourceThreadId": source, "sourcePoint": point, "createdBy": "agent", "creationSource": "mcp"}
	var result object
	var err error
	if action == "merge_back" {
		if target == "" {
			return mcpToolFailure("invalid_request", "This action needs `targetThreadId`.")
		}
		cmd["type"], cmd["targetThreadId"] = "thread.merge_back", target
		result, err = s.mergeBack(cmd, &limits)
	} else {
		target = command + ":fork"
		cmd["type"], cmd["targetThreadId"] = "thread.fork", target
		if args["title"] != nil {
			cmd["title"] = args["title"]
		}
		result, err = s.forkThread(cmd, &limits)
	}
	if err != nil {
		return mcpQueueError(mcpThreadDispatchError(err))
	}
	return mcpToolResult(orderedIdentityJSON(object{"sequence": result["sequence"], "targetThreadId": target}, "sequence", "targetThreadId"))
}
