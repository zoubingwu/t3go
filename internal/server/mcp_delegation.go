package server

import (
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
)

//go:embed mcp_delegation_tools.json
var delegationSchema []byte

var delegationTools = sync.OnceValue(func() []object {
	var rows []object
	if err := json.Unmarshal(delegationSchema, &rows); err != nil {
		panic(err)
	}
	return rows
})

func delegationResult(name string, r object) object {
	return mcpToolResult(mcpResultJSON(storageContracts.Roots["peer-result:"+name], r))
}

func (s *Server) mcpDelegation(ctx context.Context, caller mcpCaller, name string, args object) object {
	parent, limits, refused := s.mcpLinkCaller(ctx, caller, name == "delegate_task" || name == "task_cancel")
	if refused != nil {
		return mcpQueueError(refused)
	}
	if name == "orchestrator_capabilities" {
		return s.delegationCapabilities(ctx, parent, limits, args)
	}
	id := rawString(args, "taskId")
	if name == "delegate_task" {
		cmd, failure := s.delegationCommand(ctx, caller, parent, limits, args)
		if failure != nil {
			return failure
		}
		if _, err := s.requestDelegation(ctx, cmd, &caller); err != nil {
			return mcpQueueError(err)
		}
		id = "node:delegated-task:" + launchIDPart(rawString(cmd, "commandId"))
	}
	result, err := s.readDelegation(ctx, caller, id)
	if err != nil {
		return mcpQueueError(err)
	}
	if name == "task_cancel" {
		return s.cancelDelegation(ctx, caller, limits, id, args, result)
	}
	if name == "delegate_task" && args["mode"] == "wait" {
		result, err = s.waitDelegation(ctx, caller, id, rawString(result, "childThreadId"), args)
		if err != nil {
			return mcpQueueError(err)
		}
	}
	if result["workState"] == "result_available" && (name == "task_status" || args["mode"] == "wait") {
		if err := s.acknowledgeTask(ctx, caller, id); err != nil {
			return mcpQueueError(err)
		}
	}
	return delegationResult(name, result)
}

func (s *Server) delegationCommand(ctx context.Context, caller mcpCaller, parent object, limits queueCaller, args object) (object, object) {
	mode, interaction, deny := launchMcpModes(limits, args)
	if deny != nil {
		return nil, deny
	}
	target := asObject(args["target"])
	if env := rawString(target, "environmentId"); env != "" && env != s.id {
		return nil, mcpToolFailure("invalid_request", "Delegation to this linked environment is unavailable.")
	}
	if id := rawString(target, "projectId"); id != "" && id != parent["projectId"] {
		return nil, mcpToolFailure("invalid_request", "A local task runs in this thread's project. Omit target.projectId, or pass target.environmentId to run it in that environment's project.")
	}
	model, deny := s.mcpChildModel(parent, target, limits.mode)
	if deny != nil {
		return nil, deny
	}
	run, _, err := s.mcpInterruptRuns(ctx, caller.thread, rawString(parent, "activeRunId"))
	if err != nil {
		return nil, mcpQueueError(err)
	}
	if run["rootNodeId"] == nil {
		return nil, mcpToolFailure("parent_not_active", "Delegated tasks require an active run owned by this MCP provider session.")
	}
	prompt := strings.TrimSpace(rawString(args, "task"))
	if role := rawString(args, "role"); role != "" && role != "general" {
		prompt = "Act as the " + role + " sub-agent for this task.\n\n" + prompt
	}
	wake := "always"
	if args["mode"] == "wait" {
		wake = "settled_only"
	}
	cmd := object{
		"commandId": "command" + mcpCommandSuffix(caller, "delegate-task", args), "parentThreadId": caller.thread,
		"parentRunId": run["id"], "parentNodeId": run["rootNodeId"], "task": prompt, "title": args["title"],
		"modelSelection": model, "runtimeMode": mode, "interactionMode": interaction, "completionWake": wake,
		"createdBy": "agent", "creationSource": "mcp",
	}
	if args["isolation"] == "worktree" {
		p, err := projectFrom(s.exportReaders, rawString(parent, "projectId"))
		if err != nil {
			return nil, mcpQueueError(err)
		}
		root := rawString(p, "workspaceRoot")
		cwd := cmp.Or(rawString(parent, "worktreePath"), root)
		base := "HEAD"
		if gitRead(ctx, cwd, "rev-parse", "--show-toplevel") != "" {
			base = gitRead(ctx, cwd, "rev-parse", "--verify", "HEAD^{commit}")
			if base == "" || gitRead(ctx, root, "rev-parse", "--verify", base+"^{commit}") != base {
				return nil, mcpToolFailure("invalid_request", "Unable to resolve the parent checkout commit.")
			}
			if branch := rawString(parent, "branch"); branch != "" && gitRead(ctx, root, "rev-parse", "--verify", "refs/heads/"+branch) == base {
				base = branch
			}
		}
		cmd["workspaceStrategy"] = object{"type": "worktree", "baseRef": base, "startFromOrigin": false}
	}
	return cmd, nil
}

func (s *Server) mcpChildModel(parent, target object, ceiling string) (object, object) {
	model := maps.Clone(asObject(parent["modelSelection"]))
	if model == nil {
		model = object{}
	}
	instance := rawString(target, "providerInstanceId")
	if kind := rawString(target, "driverKind"); kind != "" {
		settings, err := s.runtimeSettings()
		if err != nil {
			return nil, mcpQueueError(err)
		}
		if instance == "" {
			instance = rawString(model, "instanceId")
			if configuredProvider(settings, instance).driver != kind {
				instance = kind
			}
		}
		if configuredProvider(settings, instance).driver != kind {
			return nil, mcpToolFailure("invalid_request", "The selected provider does not match the requested driver.")
		}
	}
	if instance != "" && instance != model["instanceId"] {
		model = object{"instanceId": instance}
	}
	if slug := rawString(target, "model"); slug != "" {
		model["model"] = slug
	}
	if opts, ok := target["options"]; ok {
		values := arrayField(target, "options")
		if m := asObject(opts); m != nil {
			for _, k := range slices.Sorted(maps.Keys(m)) {
				values = append(values, object{"id": k, "value": m[k]})
			}
		}
		joined := []any{}
		if len(values) > 0 {
			joined = slices.Clone(arrayField(model, "options"))
			for _, v := range values {
				i := slices.IndexFunc(joined, func(old any) bool { return asObject(old)["id"] == asObject(v)["id"] })
				if i < 0 {
					joined = append(joined, v)
				} else {
					joined[i] = v
				}
			}
		}
		model["options"] = joined
	}
	if model["model"] == nil {
		s.mu.Lock()
		provider := s.providers.byID[rawString(model, "instanceId")]
		models := providerRows(provider["models"])
		s.mu.Unlock()
		if len(models) == 0 {
			return nil, mcpToolFailure("model_unavailable", fmt.Sprintf("Provider %s has no model available for inheritance.", model["instanceId"]))
		}
		model["model"] = models[0]["slug"]
	}
	if target["model"] != nil || target["providerInstanceId"] != nil || target["driverKind"] != nil || target["options"] != nil {
		if deny := s.checkLaunchModel(model, parent, ceiling); deny != nil {
			return nil, deny
		}
	}
	return model, nil
}
