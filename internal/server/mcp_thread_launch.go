package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/google/uuid"
)

//go:embed mcp_thread_launch_tool.json
var mcpThreadLaunchSchema []byte

// Only the trusted caller supplies the origin inherited by the new thread.
type mcpLaunchOrigin struct {
	sender                        string
	link, delegatedFrom, workflow object
	titleRenamed                  bool
}

func launchMcpModes(limits queueCaller, args object) (string, string, object) {
	mode := rawString(args, "runtimeMode")
	if mode == "" || mode == "inherit" {
		mode = limits.mode
	}
	if slices.Index(mcpRuntimeModes, mode) > slices.Index(mcpRuntimeModes, limits.mode) {
		return "", "", mcpToolFailure("runtime_mode_escalation_denied", "Child runtime mode "+mode+" is broader than parent mode "+limits.mode+".")
	}
	interaction := rawString(args, "interactionMode")
	if interaction == "" || interaction == "inherit" {
		interaction = limits.interaction
	}
	if interaction == "default" && limits.interaction == "plan" {
		return "", "", mcpToolFailure("interaction_mode_escalation_denied", "Child interaction mode default is broader than parent mode plan.")
	}
	return mode, interaction, nil
}

func mcpLaunchMessageProblem(args object) string {
	text := rawString(args, "message")
	files := arrayField(args, "attachments")
	if args["generateTitle"] == true && strings.Trim(text, jsWhitespace) == "" && len(files) == 0 {
		return "Title generation requires a message or attachments. No thread was created."
	}
	schema := asObject(args["outputSchema"])
	if reason := outputPromptProblem(schema, strings.Trim(text, jsWhitespace), len(files)); reason != "" {
		return reason
	}
	if schema != nil && text == "" {
		return "outputSchema needs a message that asks for the result."
	}
	for _, f := range files {
		if pendingParts(rawString(asObject(f), "id")) == nil {
			return "A new thread accepts only pending attachment uploads."
		}
	}
	if args["scratch"] == true && (args["projectId"] != nil || args["workspaceStrategy"] != nil) {
		return "scratch:true picks its own project and folder; omit projectId and workspaceStrategy."
	}
	return ""
}

func mcpLaunchID(caller mcpCaller, key string) string {
	if key == "" {
		return "mcp:" + uuid.NewString()
	}
	namespace := caller.namespace
	if caller.thread == "" {
		namespace = "client:" + caller.ID
	}
	return fmt.Sprintf("mcp:launch:%x", sha256.Sum256([]byte(jsJSON([]string{namespace, key}))))
}

func (s *Server) mcpThreadLaunch(ctx context.Context, caller mcpCaller, args object) object {
	parent, limits, refused := s.mcpLinkCaller(ctx, caller, true)
	if refused != nil {
		return mcpQueueError(refused)
	}
	mode, interaction, failure := launchMcpModes(limits, args)
	if failure != nil {
		return failure
	}
	if msg := mcpLaunchMessageProblem(args); msg != "" {
		return mcpToolFailure("invalid_request", msg)
	}
	projectID := cmp.Or(rawString(args, "projectId"), rawString(parent, "projectId"))
	if args["scratch"] == true {
		p, err := s.ensureScratch()
		if err != nil {
			return mcpQueueError(err)
		}
		projectID = rawString(p, "projectId")
	}
	if projectID == "" {
		return mcpToolFailure("target_required", "Pass projectId: this MCP client is not running inside a T3 thread.")
	}
	id := mcpLaunchID(caller, rawString(args, "clientRequestId"))
	var previous object
	if args["clientRequestId"] != nil {
		p, err := threadRow(s.exportReaders, id)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return mcpQueueError(err)
		}
		if p != nil && p["deletedAt"] == nil {
			if p["projectId"] != projectID {
				return mcpToolFailure("invalid_request", "A launch retry must use the original project.")
			}
			previous = p
		}
	}
	project, err := projectFrom(s.exportReaders, projectID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && project["deletedAt"] != nil {
		return mcpToolFailure("invalid_request", "The project was not found.")
	}
	if err != nil {
		return mcpQueueError(err)
	}
	settings, err := s.threadLaunchSettings(projectID, project)
	if err != nil {
		return mcpQueueError(err)
	}
	root := rawString(project, "workspaceRoot")
	strategy, failure := mcpLaunchWorkspace(ctx, root, args, settings, parent != nil, previous != nil)
	if failure != nil {
		return failure
	}
	model := asObject(args["modelSelection"])
	if previous == nil && model != nil {
		if failure := s.checkLaunchModel(model, parent, limits.mode); failure != nil {
			return failure
		}
	}
	if model == nil {
		model = asObject(previous["modelSelection"])
	}
	if model == nil {
		model = asObject(parent["modelSelection"])
	}
	if parent == nil {
		if model == nil {
			model = asObject(settings["defaultModelSelection"])
		}
		if m := rawString(settings, "defaultRuntimeMode"); args["runtimeMode"] == nil && m != "" && slices.Index(mcpRuntimeModes, m) <= slices.Index(mcpRuntimeModes, mode) {
			mode = m
		}
	}
	if model == nil {
		return mcpToolFailure("invalid_request", "Pass modelSelection: the project has no default model. orchestrator_capabilities lists providers and models.")
	}
	origin := &mcpLaunchOrigin{sender: caller.thread, link: limits.link, titleRenamed: args["generateTitle"] != true}
	if origin.link != nil {
		origin.delegatedFrom = asObject(args["delegatedFrom"])
		origin.workflow = asObject(args["workflowRun"])
	}
	p := object{"commandId": id, "threadId": id, "projectId": projectID, "creationSource": "mcp", "title": args["title"], "runtimeMode": mode, "interactionMode": interaction, "workspaceStrategy": strategy, "modelSelection": model}
	if args["message"] != nil || len(arrayField(args, "attachments")) > 0 {
		p["initialMessage"] = object{"text": rawString(args, "message"), "attachments": args["attachments"], "messageId": id, "outputSchema": args["outputSchema"]}
	}
	reply, err := s.launchWithOrigin(p, origin)
	if err != nil {
		return mcpLaunchFailure(err, strategy)
	}
	projection := asObject(reply["projection"])
	thread := asObject(projection["thread"])
	result := object{"threadId": id, "link": s.mcpThreadLink(caller, id, rawString(thread, "title")), "projectId": projectID, "modelSelection": thread["modelSelection"], "runId": nil, "status": nil}
	runs, _ := projection["runs"].([]object)
	for _, r := range runs {
		if r["userMessageId"] == id {
			result["runId"], result["status"] = r["id"], r["status"]
			break
		}
	}
	return mcpToolResult(mcpResultJSON(storageContracts.Roots["peer-result:t3_thread_launch"], result))
}

func (s *Server) threadLaunchSettings(id string, project object) (object, error) {
	s.hostFiles.RLock()
	defer s.hostFiles.RUnlock()
	raw, err := s.runtimeSettings()
	if err != nil {
		return nil, err
	}
	var effective object
	if err := json.Unmarshal(defaults, &effective); err != nil {
		return nil, err
	}
	maps.Copy(effective, raw)
	overrides := object{}
	if effective["projectSettingsFolded"] != true {
		for _, key := range []string{"defaultModelSelection", "defaultThreadEnvMode"} {
			if project[key] != nil {
				overrides[key] = project[key]
			}
		}
	}
	maps.Copy(overrides, asObject(asObject(raw[projectOverrides])[id]))
	if model := asObject(overrides["defaultModelSelection"]); model != nil && !mcpProjectModelVisible(effective, id, model) {
		delete(overrides, "defaultModelSelection")
	}
	maps.Copy(effective, overrides)
	return effective, nil
}

func mcpLaunchWorkspace(ctx context.Context, root string, args, settings object, inside, replay bool) (object, object) {
	strategy := maps.Clone(asObject(args["workspaceStrategy"]))
	if strategy["type"] == "existing_worktree" {
		real := realOrClean(rawString(strategy, "worktreePath"))
		if !slices.Contains(cliGitCheckouts(ctx, root), real) {
			return nil, mcpToolFailure("invalid_request", "worktreePath must be one of the project's git worktrees. t3_worktree_list shows them.")
		}
		strategy["worktreePath"] = real
	}
	if strategy == nil && !inside && !replay {
		mode := rawString(settings, "defaultThreadEnvMode")
		if mode == "" {
			mode = rawString(projectFile(root), "defaultThreadEnvMode")
		}
		if mode == "worktree" && taskHasCommit(ctx, root, "HEAD") {
			if branch := gitRead(ctx, root, "symbolic-ref", "--quiet", "--short", "HEAD"); branch != "" {
				strategy = object{"type": "worktree", "baseRef": branch}
			}
		}
	}
	if strategy == nil {
		return object{"type": "root"}, nil
	}
	if strategy["type"] == "worktree" && strategy["startFromOrigin"] == nil {
		strategy["startFromOrigin"] = settings["newWorktreesStartFromOrigin"] == true
	}
	return strategy, nil
}

func mcpLaunchFailure(err error, strategy object) object {
	var f *rpcFailure
	if !errors.As(err, &f) {
		return mcpToolFailure("orchestration_error", "The operation could not be completed.")
	}
	cause := asObject(f.value["cause"])
	msg := rawString(f.value, "message")
	var hint string
	switch cause["name"] {
	case "ThreadLaunchNotRepositoryError":
		hint = "Use workspaceStrategy: {type: \"root\"}, or pass the projectId of a Git repository."
	case "ThreadLaunchBranchExistsError":
		hint = "Pass a branch name that does not exist yet, or omit branch to get a generated name."
	case "TaskFolderError":
		hint = "Pass `repositories` paths from the project's tracked Git folders."
	case "ThreadLaunchBranchConflictError":
		branch := rawString(strategy, "branch")
		hint = "Pass a name that does not nest under or contain an existing branch"
		if sibling := strings.ReplaceAll(branch, "/", "-"); sibling != branch {
			hint += ", such as \"" + sibling + "\""
		}
		hint += "."
	case "ThreadLaunchBaseRefError":
		hint = "Pass a branch, tag, or commit that exists there"
		if strategy["startFromOrigin"] == true {
			hint += "; no remote of the project has it either."
		} else {
			hint += ", or set startFromOrigin:true if it exists only on a remote."
		}
	case "ThreadLaunchError":
		if nested := asObject(cause["cause"]); nested["name"] == aboveModeCeiling {
			return mcpToolFailure("invalid_request", rawString(nested, "message"))
		}
		return mcpToolFailure("orchestration_error", "The operation could not be completed.")
	case "ThreadManagementProviderInstanceDisabledError":
		return mcpToolFailure("invalid_request", msg)
	default:
		if f.value["_tag"] == "AttachmentClaimError" {
			return mcpToolFailure("orchestration_error", msg)
		}
		return mcpToolFailure("orchestration_error", "The operation could not be completed.")
	}
	return mcpToolFailure("invalid_request", msg+" No thread was created. "+hint)
}

func (s *Server) checkLaunchModel(model, parent object, ceiling string) object {
	instance := rawString(model, "instanceId")
	s.mu.Lock()
	provider := s.providers.byID[instance]
	s.mu.Unlock()
	options := arrayField(model, "options")
	for _, v := range options {
		opt := asObject(v)
		if ceiling == "full-access" || opt["id"] != "_t3/session-mode" {
			continue
		}
		held := asObject(parent["modelSelection"])
		if held["instanceId"] == instance && slices.ContainsFunc(arrayField(held, "options"), func(v any) bool { return maps.Equal(asObject(v), opt) }) {
			continue
		}
		return mcpToolFailure("runtime_mode_escalation_denied", "Option _t3/session-mode sets the agent's own mode, which T3 cannot hold to "+ceiling+". Only a full-access caller may set it; leave it out.")
	}
	if provider["instanceId"] != instance {
		return nil
	}
	models, _ := provider["models"].([]object)
	slug := rawString(model, "model")
	if len(models) > 0 && !slices.ContainsFunc(models, func(m object) bool { return m["slug"] == slug }) {
		for _, required := range providerRows(provider["updateRequiredModels"]) {
			if required["slug"] != slug {
				continue
			}
			detected := "an unknown version"
			if version := cmp.Or(rawString(provider, "installedVersion"), rawString(provider, "version")); version != "" {
				detected = "v" + strings.TrimPrefix(version, "v")
			}
			minimum := strings.TrimPrefix(rawString(required, "minVersion"), "v")
			message := fmt.Sprintf("Model %s needs provider %s at v%s or newer, but the detected CLI is %s. Ask the user to update it or point the provider's binary path at a newer install.", slug, instance, minimum, detected)
			return mcpToolFailure("model_unavailable", message)
		}
		var close, names []string
		segment := func(k string) string { return k[strings.LastIndex(k, "/")+1:] }
		for _, m := range models {
			name := rawString(m, "slug")
			if strings.EqualFold(segment(name), segment(slug)) {
				close = append(close, name)
			}
			names = append(names, name)
		}
		hint := "Advertised models: " + strings.Join(names[:min(8, len(names))], ", ")
		if len(names) > 8 {
			hint += fmt.Sprintf(" and %d more; orchestrator_capabilities with search finds them", len(names)-8)
		}
		hint += "."
		if len(close) > 0 {
			hint = "Did you mean " + strings.Join(close[:min(8, len(close))], ", ") + "?"
		}
		return mcpToolFailure("model_unavailable", "Model "+slug+" is not advertised by provider "+instance+". "+hint)
	}
	ids := map[string]bool{}
	var problems []string
	for _, v := range options {
		key := rawString(asObject(v), "id")
		if ids[key] {
			problems = append(problems, "Option "+key+" was specified more than once.")
		}
		ids[key] = true
	}
	if len(problems) > 0 {
		return mcpToolFailure("invalid_request", "Model "+slug+" on provider "+instance+" rejected options: "+strings.Join(problems, " "))
	}
	return nil
}
