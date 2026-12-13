package server

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"strings"
)

func decodeMcpTaskSchedule(v any, path string, issues *[]string) any {
	encoded, isText := v.(string)
	if isText {
		if json.Unmarshal([]byte(encoded), &v) != nil {
			*issues = append(*issues, "Expected a valid JSON string\n  at "+path)
			return nil
		}
	}
	shape := storageContracts.Nodes[storageContracts.Roots["ScheduledTaskUpsertInput"]].Fields["schedule"]
	start := len(*issues)
	decoded := decodeMcpProjectField(shape, v, "schedule", path, issues)
	if !isText && asObject(v) == nil && len(*issues) > start {
		(*issues)[start] = strings.Replace((*issues)[start], "\n  at ", " | string | null\n  at ", 1)
	}
	schedule := asObject(decoded)
	if runAt, ok := schedule["runAt"].(string); ok && schedule["type"] == "once" && !validTaskOnce(runAt) {
		*issues = append(*issues, "Expected an ISO date and time with an offset.\n  at "+settingPath(path, "runAt"))
	}
	return decoded
}

func scheduleBaseRef(ctx context.Context, root string) string {
	exists := func(ref string) bool {
		return gitRead(ctx, root, "rev-parse", "--verify", "--quiet", ref+"^{commit}") != ""
	}
	if remote := primaryPullRemote(ctx, root); remote != "" {
		for _, branch := range []string{statusDefaultBranch(ctx, root, remote), "main", "master"} {
			if branch != "" && exists("refs/remotes/"+remote+"/"+branch) {
				return remote + "/" + branch
			}
		}
	}
	if !exists("refs/heads/main") && exists("refs/heads/master") {
		return "master"
	}
	return "main"
}

func (s *Server) scheduleProject(id string) (object, object) {
	project, err := projectFrom(s.exportReaders, id)
	if errors.Is(err, sql.ErrNoRows) || err == nil && project["deletedAt"] != nil {
		return nil, mcpToolFailure("invalid_request", "Project "+id+" was not found.")
	}
	if err != nil {
		return nil, mcpQueueError(err)
	}
	return project, nil
}

func scheduleStrategy(ctx context.Context, project object, bound bool) object {
	if bound {
		return object{"type": "root"}
	}
	return object{"type": "worktree", "baseRef": scheduleBaseRef(ctx, rawString(project, "workspaceRoot")), "startFromOrigin": true}
}

func checkScheduleBind(args, parent object, project string) object {
	if args["bindToCurrentThread"] != true {
		return nil
	}
	if parent == nil {
		return mcpToolFailure("invalid_request", "bindToCurrentThread needs an agent running inside a T3 thread.")
	}
	if parent["projectId"] != project {
		return mcpToolFailure("invalid_request", "bindToCurrentThread binds to this thread, which belongs to a different project.")
	}
	return nil
}

func (s *Server) findMcpScheduled(ctx context.Context, id string, limits queueCaller) (object, object) {
	page, err := s.scheduledTaskList(ctx)
	if err != nil {
		return nil, mcpToolFailure("orchestration_error", "Could not load scheduled task: Could not list schedule tasks.")
	}
	for _, t := range page["tasks"].([]object) {
		if t["id"] == id {
			return t, s.checkScheduledTaskModes(ctx, limits, t)
		}
	}
	return nil, nil
}

func (s *Server) newMcpScheduled(ctx context.Context, caller mcpCaller, parent, args object, limits queueCaller) (object, object) {
	if args["prompt"] == nil || args["schedule"] == nil {
		return nil, mcpToolFailure("invalid_request", "A new scheduled task needs `prompt` and `schedule`.")
	}
	id := cmp.Or(rawString(args, "projectId"), rawString(parent, "projectId"))
	if id == "" {
		return nil, mcpToolFailure("target_required", "Pass projectId: this MCP client is not running inside a T3 thread.")
	}
	project, failure := s.scheduleProject(id)
	if failure != nil {
		return nil, failure
	}
	if failure := checkScheduleBind(args, parent, id); failure != nil {
		return nil, failure
	}
	model := asObject(parent["modelSelection"])
	if model == nil {
		settings, err := s.threadLaunchSettings(id, project)
		if err != nil {
			return nil, mcpToolFailure("orchestration_error", "Unable to read server settings.")
		}
		model = asObject(settings["defaultModelSelection"])
		if model == nil {
			return nil, mcpToolFailure("invalid_request", "Project "+id+" has no default model, so this caller cannot pick one for it.")
		}
	}
	first, _, _ := strings.Cut(rawString(args, "prompt"), "\n")
	title := cmp.Or(rawString(args, "title"), utf16Prefix(strings.Trim(first, jsWhitespace), 80), "Scheduled task")
	bound := args["bindToCurrentThread"] == true || args["bindToCurrentThread"] == nil && parent["projectId"] == id
	input := object{"title": title, "prompt": args["prompt"], "enabled": args["enabled"] != false,
		"schedule": args["schedule"], "projectId": id, "threadMode": "new_thread",
		"workspaceStrategy": scheduleStrategy(ctx, project, bound), "modelSelection": model,
		"runtimeMode": limits.mode, "interactionMode": limits.interaction, "createdBy": "agent", "creationSource": "mcp"}
	if bound {
		input["threadId"], input["threadMode"] = parent["id"], "continue"
	}
	if args["freshSession"] == true {
		input["threadMode"] = "fresh_session"
	}
	if key := rawString(args, "clientRequestId"); key != "" {
		ns := caller.namespace
		if caller.thread == "" {
			ns = "client:" + caller.ID
		}
		command := "command:mcp:" + githubURIComponent(ns) + ":schedule-task:" + githubURIComponent(key)
		input["commandId"] = command
		if _, failure := s.findMcpScheduled(ctx, "scheduled-task:"+command, limits); failure != nil {
			return nil, failure
		}
	}
	return input, nil
}

func (s *Server) editMcpScheduled(ctx context.Context, parent, args object, limits queueCaller) (object, object) {
	id := rawString(args, "scheduledTaskId")
	existing, failure := s.findMcpScheduled(ctx, id, limits)
	if failure != nil {
		return nil, failure
	}
	if existing == nil {
		return nil, mcpToolFailure("task_not_found", "Scheduled task "+id+" was not found.")
	}
	project := rawString(existing, "projectId")
	if fail := checkScheduleBind(args, parent, project); fail != nil {
		return nil, fail
	}
	bind, fresh := args["bindToCurrentThread"], args["freshSession"]
	if bind == false && fresh == true && existing["threadId"] != nil {
		return nil, mcpToolFailure("invalid_request", "To move this task to a new thread with fresh sessions, first unbind it with bindToCurrentThread: false, then set freshSession: true in a second call.")
	}
	input := maps.Clone(existing)
	input["requireExisting"] = true
	for _, key := range []string{"title", "prompt", "enabled", "schedule"} {
		if v := args[key]; v != nil {
			input[key] = v
		}
	}
	if bind != nil {
		input["threadId"] = nil
		if bind == true {
			input["threadId"] = parent["id"]
		}
	}
	bound := input["threadId"] != nil
	if bound != (existing["threadId"] != nil) {
		input["workspaceStrategy"] = object{"type": "root"}
		if !bound {
			p, failure := s.scheduleProject(project)
			if failure != nil {
				return nil, failure
			}
			input["workspaceStrategy"] = scheduleStrategy(ctx, p, false)
		}
	}
	mode := rawString(existing, "threadMode")
	if mode == "" {
		mode = "new_thread"
		if existing["threadId"] != nil {
			mode = "continue"
		}
	}
	if bind != nil || fresh != nil {
		switch {
		case fresh == true || fresh == nil && bind != false && mode == "fresh_session":
			mode = "fresh_session"
		case !bound && (bind == false || mode == "new_thread"):
			mode = "new_thread"
		default:
			mode = "continue"
		}
	}
	input["threadMode"] = mode
	return input, nil
}

func (s *Server) mcpSaveSchedule(ctx context.Context, caller mcpCaller, args object) object {
	parent, limits, refused := s.mcpLinkCaller(ctx, caller, true)
	if refused != nil {
		return mcpQueueError(refused)
	}
	create := args["scheduledTaskId"] == nil
	if link := limits.link; link != nil && link["access"] != "full-access" {
		action := "change this environment's scheduled tasks"
		if create {
			action = "schedule tasks in this environment"
		}
		return mcpToolFailure("capability_denied", "This work was started from "+rawString(link, "label")+" through a linked environment, so it cannot "+action+". A link paired with full access is not limited this way.")
	}
	var input, failure object
	if create {
		input, failure = s.newMcpScheduled(ctx, caller, parent, args, limits)
	} else {
		input, failure = s.editMcpScheduled(ctx, parent, args, limits)
	}
	if failure != nil {
		return failure
	}
	normalizeScheduleSaveInput(input)
	saved, err := s.saveScheduledTask(ctx, input, limits.mode == "full-access" && limits.interaction == "default")
	if err != nil {
		prefix := "Could not update scheduled task: "
		if create {
			prefix = "Could not schedule task: "
		}
		return mcpToolFailure("orchestration_error", prefix+err.Error())
	}
	task := asObject(saved["task"])
	summary := mcpTaskSummary(task)
	if url := asObject(task["webhook"])["url"]; create && url != nil && task["blockedByPolicy"] == nil {
		live := parent == nil
		if !live {
			t, err := s.mcpCallingThread(ctx, caller.thread)
			live = err == nil && caller.liveThread(t)
		}
		if live && s.checkScheduledTaskModes(ctx, limits, task) == nil {
			summary["webhookUrl"] = url
		}
	}
	return mcpToolResult(mcpResultJSON(storageContracts.Roots["peer-result:schedule_task"], summary))
}
