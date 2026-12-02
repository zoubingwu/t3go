package server

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"slices"
	"sync"
)

//go:embed mcp_environment_links_tool.json
var environmentLinksSchema []byte

//go:embed mcp_environment_link_tool.json
var environmentLinkSchema []byte

//go:embed mcp_environment_unlink_tool.json
var environmentUnlinkSchema []byte

var mcpLinkTools = sync.OnceValue(func() []object {
	var tools []object
	for _, schema := range [][]byte{environmentLinksSchema, environmentLinkSchema, environmentUnlinkSchema} {
		var tool object
		if err := json.Unmarshal(schema, &tool); err != nil {
			panic(err)
		}
		tools = append(tools, tool)
	}
	return tools
})

func (s *Server) linksEnabled() bool {
	settings, _ := readSettingsData(s.settingsPath())
	return settings["linkedEnvironmentsEnabled"] == true
}

func (s *Server) mcpEnvironmentLinks(ctx context.Context, caller mcpCaller) object {
	_, limits, refusal := s.mcpLinkCaller(ctx, caller, false)
	if refusal != nil {
		return mcpToolFailure(refusal.code, refusal.message)
	}
	if link := limits.link; link != nil && link["access"] != "full-access" {
		return mcpToolFailure("capability_denied", "This work was started from "+rawString(link, "label")+" through a linked environment, so it cannot use this environment's links. A link paired with full access is not limited this way.")
	}
	links, err := s.readPeerLinks(ctx)
	if err != nil {
		return mcpToolFailure("orchestration_error", err.Error())
	}
	s.checkPeerStatuses(ctx, links)
	rows := make([]json.RawMessage, 0, len(links))
	for _, link := range links {
		row := object{"environmentId": link.EnvironmentID, "label": link.Label, "status": link.Status, "access": link.Access, "expiresAt": link.ExpiresAt, "lastError": link.LastError}
		rows = append(rows, json.RawMessage(orderedIdentityJSON(row, "environmentId", "label", "status", "access", "expiresAt", "lastError")))
	}
	result := object{"environmentId": s.id, "links": rows, "notListed": "Not listed: not linked yet. Call t3_environment_link with a hint from the user's words."}
	return mcpToolResult(orderedIdentityJSON(result, "environmentId", "links", "notListed"))
}

func (s *Server) mcpActiveCaller(ctx context.Context, caller mcpCaller, write bool) (object, *mcpRefusal) {
	if write && caller.thread == "" && !slices.Contains(caller.Scopes, "orchestration:operate") {
		return nil, &mcpRefusal{"capability_denied", "This tool changes the environment, and this MCP client was approved for read-only access."}
	}
	var thread object
	if caller.thread != "" {
		var err error
		thread, err = s.mcpCallingThread(ctx, caller.thread)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (thread == nil || thread["deletedAt"] != nil) {
			return nil, &mcpRefusal{"thread_not_found", "The calling thread was not found."}
		}
		if err != nil {
			return nil, &mcpRefusal{"orchestration_error", "The operation could not be completed."}
		}
		if write && !caller.liveThread(thread) {
			return nil, &mcpRefusal{"parent_not_active", "The calling provider no longer owns an active thread run."}
		}
	}
	return thread, nil
}

func (s *Server) mcpLinkCaller(ctx context.Context, caller mcpCaller, write bool) (object, queueCaller, *mcpRefusal) {
	thread, refused := s.mcpActiveCaller(ctx, caller, write)
	if refused != nil {
		return nil, queueCaller{}, refused
	}
	limits := caller.queueLimits(thread)
	if caller.thread == "" && s.policy != nil {
		if mode := rawString(asObject(s.policy.data["limits"]), "maxRuntimeMode"); mode != "" && slices.Index(mcpRuntimeModes, mode) < slices.Index(mcpRuntimeModes, limits.mode) {
			limits.mode = mode
		}
	}
	return thread, limits, nil
}

const mcpEnvironmentAccessRequired = "Changing projects or environment settings needs a live full-access/default calling thread or a full-access client."

func (s *Server) checkEnvironmentWrite(ctx context.Context, caller mcpCaller, allowLinked bool) object {
	_, limits, refusal := s.mcpLinkCaller(ctx, caller, true)
	if refusal != nil {
		return mcpToolFailure(refusal.code, refusal.message)
	}
	if link := limits.link; link != nil && link["access"] != "full-access" {
		prefix := "This work was started from " + rawString(link, "label") + " through a linked environment, so "
		const suffix = " A link paired with full access is not limited this way."
		if !allowLinked {
			return mcpToolFailure("capability_denied", prefix+"it cannot change projects or environment settings."+suffix)
		}
		if limits.mode != "full-access" || limits.interaction != "default" {
			access := rawString(link, "access")
			if access != "" {
				access += " "
			}
			return mcpToolFailure("capability_denied", prefix+"it has that link's "+access+"access, which is below the full access needed to change projects or environment settings."+suffix)
		}
	}
	if limits.mode != "full-access" || limits.interaction != "default" {
		return mcpToolFailure("capability_denied", mcpEnvironmentAccessRequired)
	}
	return nil
}

func (s *Server) mcpEnvironmentUnlink(ctx context.Context, caller mcpCaller, id string) object {
	if failure := s.checkEnvironmentWrite(ctx, caller, false); failure != nil {
		return failure
	}
	result, err := s.unlinkPeer(ctx, id)
	if err != nil {
		return mcpToolFailure("orchestration_error", err.Error())
	}
	result["environmentId"] = id
	return mcpToolResult(orderedIdentityJSON(result, "environmentId", "removed", "endedThere"))
}
