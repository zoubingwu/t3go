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
			summary := mcpTaskSummary(task)
			if id == "" {
				delete(summary, "prompt")
			}
			summaries = append(summaries, summary)
		}
	}
	shape := storageContracts.Roots["peer-result:"+name]
	if !write {
		return mcpToolResult(mcpResultJSON(shape, object{"tasks": summaries}))
	}
	if selected == nil {
		return mcpToolFailure("task_not_found", "Scheduled task "+id+" was not found.")
	}
	if failure := s.checkScheduledTaskModes(ctx, limits, selected); failure != nil {
		return failure
	}
	if _, err := s.deleteScheduledTask(ctx, id); err != nil {
		return mcpToolFailure("orchestration_error", "Could not delete scheduled task: "+err.Error())
	}
	return mcpToolResult(mcpResultJSON(shape, object{"scheduledTaskId": id, "deleted": true}))
}

func (s *Server) checkScheduledTaskModes(ctx context.Context, limits queueCaller, selected object) object {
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
	return nil
}

//go:embed mcp_scheduled_run_tool.json
var mcpScheduledRunSchema []byte

func (s *Server) mcpRunScheduled(ctx context.Context, caller mcpCaller, args object) object {
	if fail := s.checkEnvironmentWrite(ctx, caller, false); fail != nil {
		return fail
	}
	page, err := s.scheduledTaskList(ctx)
	if err != nil {
		return mcpQueueError(err)
	}
	id := rawString(args, "taskId")
	found := false
	for _, t := range page["tasks"].([]object) {
		if t["id"] == id {
			found = true
			break
		}
	}
	if !found {
		return mcpToolFailure("invalid_request", "The scheduled task was not found.")
	}
	run, err := s.runScheduledTask(ctx, id, "manual")
	if err != nil {
		return mcpToolFailure("orchestration_error", err.Error())
	}
	task := asObject(run["task"])
	result := object{"taskId": id, "threadId": run["threadId"]}
	if thread, ok := run["threadId"].(string); ok && thread != "" {
		result["link"] = s.mcpThreadLink(caller, thread, "")
	}
	for _, k := range []string{"lastRunStatus", "lastRunError", "runCount", "nextRunAt"} {
		result[k] = task[k]
	}
	return mcpToolResult(mcpResultJSON(storageContracts.Roots["peer-result:run_scheduled_task_now"], result))
}
