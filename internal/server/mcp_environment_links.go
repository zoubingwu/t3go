package server

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"sync"
)

//go:embed mcp_environment_links_tool.json
var environmentLinksSchema []byte

var mcpEnvironmentLinksTool = sync.OnceValue(func() object {
	var tool object
	if err := json.Unmarshal(environmentLinksSchema, &tool); err != nil {
		panic(err)
	}
	return tool
})

func (s *Server) linksEnabled() bool {
	settings, _ := readSettingsData(s.settingsPath())
	return settings["linkedEnvironmentsEnabled"] == true
}

func (s *Server) mcpEnvironmentLinks(ctx context.Context, caller mcpCaller) object {
	var thread object
	if caller.thread != "" {
		var err error
		thread, err = s.mcpCallingThread(ctx, caller.thread)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (thread == nil || thread["deletedAt"] != nil) {
			return mcpToolFailure("thread_not_found", "The calling thread was not found.")
		}
		if err != nil {
			return mcpQueueError(err)
		}
	}
	if link := caller.queueLimits(thread).link; link != nil && link["access"] != "full-access" {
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
