package server

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
)

//go:embed mcp_scheduled_tools.json
var mcpScheduleSchemas []byte

func mcpTaskSummary(task object) object {
	out := object{"scheduledTaskId": task["id"], "boundThreadId": task["threadId"], "freshSession": task["threadMode"] == "fresh_session"}
	for _, key := range []string{"title", "prompt", "enabled", "projectId", "schedule", "nextRunAt", "lastRunStatus", "blockedByPolicy"} {
		if val, ok := task[key]; ok {
			out[key] = val
		}
	}
	if webhook := asObject(task["webhook"]); webhook != nil {
		out["webhookSignature"] = "none"
		if webhook["hasSecret"] == true {
			out["webhookSignature"] = "set"
		}
	}
	return out
}

func (s *Server) mcpSchedule(ctx context.Context, caller mcpCaller, name string, args object) object {
	write := name == "delete_scheduled_task"
	parent, limits, refusal := s.mcpLinkCaller(ctx, caller, write)
	if refusal != nil {
		return mcpQueueError(refusal)
	}
	if link := limits.link; write && link != nil && link["access"] != "full-access" {
		return mcpToolFailure("capability_denied", "This work was started from "+rawString(link, "label")+" through a linked environment, so it cannot change this environment's scheduled tasks. A link paired with full access is not limited this way.")
	}
	page, err := s.scheduledTaskList(ctx)
	if err != nil {
		detail := "Could not list scheduled tasks: "
		if write {
			detail = "Could not load scheduled task: "
		}
		return mcpToolFailure("orchestration_error", detail+"Could not list schedule tasks.")
	}
	id, project := rawString(args, "scheduledTaskId"), rawString(args, "projectId")
	if project == "" {
		project = rawString(parent, "projectId")
	}
	var selected object
	summaries := []any{}
	for _, task := range page["tasks"].([]object) {
		if id != "" && id != task["id"] {
			continue
		}
		if write {
			selected = task
			break
		}
		if project == "" || project == task["projectId"] {
			summaries = append(summaries, mcpTaskSummary(task))
		}
	}
	shape := storageContracts.Roots["peer-result:"+name]
	if !write {
		return mcpToolResult(mcpResultJSON(shape, object{"tasks": summaries}))
	}
	if selected == nil {
		return mcpToolFailure("task_not_found", "Scheduled task "+id+" was not found.")
	}
	if _, _, failure := launchMcpModes(limits, selected); failure != nil {
		return failure
	}
	if thread := rawString(selected, "threadId"); thread != "" {
		t, err := s.mcpCallingThread(ctx, thread)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return mcpQueueError(err)
		}
		if t != nil && t["deletedAt"] == nil {
			if _, _, failure := launchMcpModes(limits, t); failure != nil {
				return failure
			}
		}
	}
	if _, err := s.deleteScheduledTask(ctx, id); err != nil {
		return mcpToolFailure("orchestration_error", "Could not delete scheduled task: "+err.Error())
	}
	return mcpToolResult(mcpResultJSON(shape, object{"scheduledTaskId": id, "deleted": true}))
}
