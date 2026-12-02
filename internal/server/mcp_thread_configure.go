package server

import (
	"cmp"
	"context"
	_ "embed"
	"fmt"
	"slices"

	"github.com/google/uuid"
)

//go:embed mcp_thread_configure_tool.json
var mcpThreadConfigureSchema []byte

func agentModeSelectionFailure(model, current, provider object, ceiling string) object {
	if ceiling == "full-access" || len(arrayField(model, "options")) == 0 {
		return nil
	}
	modeIDs := map[string]bool{"_t3/session-mode": true}
	for _, m := range providerRows(provider["models"]) {
		for _, d := range providerRows(asObject(m["capabilities"])["optionDescriptors"]) {
			if d["role"] == "mode" {
				modeIDs[rawString(d, "id")] = true
			}
		}
	}
	for _, v := range arrayField(model, "options") {
		opt := asObject(v)
		id := rawString(opt, "id")
		if !modeIDs[id] {
			continue
		}
		held := current["instanceId"] == model["instanceId"] && slices.ContainsFunc(arrayField(current, "options"), func(v any) bool {
			old := asObject(v)
			return old["id"] == id && old["value"] == opt["value"]
		})
		if !held {
			return mcpToolFailure("runtime_mode_escalation_denied", fmt.Sprintf("Option %s sets the agent's own mode, which T3 cannot hold to %s. Only a full-access caller may set it; leave it out.", id, ceiling))
		}
	}
	return nil
}

func (s *Server) mcpThreadConfigure(ctx context.Context, caller mcpCaller, args object) object {
	model := asObject(args["modelSelection"])
	_, limits, refusal := s.mcpLinkCaller(ctx, caller, model != nil)
	if refusal != nil {
		return mcpQueueError(refusal)
	}
	id := cmp.Or(rawString(args, "threadId"), caller.thread)
	t, failure := s.mcpThreadTarget(caller, limits, id, model != nil)
	if failure != nil {
		return failure
	}
	if model == nil {
		result := object{"threadId": id, "modelSelection": t["modelSelection"], "runtimeMode": t["runtimeMode"], "interactionMode": t["interactionMode"]}
		return mcpToolResult(orderedIdentityJSON(result, "threadId", "modelSelection", "runtimeMode", "interactionMode"))
	}
	s.mu.Lock()
	provider := s.providers.byID[rawString(model, "instanceId")]
	s.mu.Unlock()
	if failure := agentModeSelectionFailure(model, asObject(t["modelSelection"]), provider, limits.mode); failure != nil {
		return failure
	}
	kind := "thread.model-selection.set"
	if t["providerInstanceId"] != model["instanceId"] {
		kind = "provider.switch"
	}
	result, err := s.changeThreadAs(object{"type": kind, "threadId": id, "modelSelection": model, "commandId": "mcp:" + uuid.NewString()}, &limits)
	if err != nil {
		return mcpQueueError(mcpThreadDispatchError(err))
	}
	return mcpToolResult(orderedIdentityJSON(result, "sequence"))
}
