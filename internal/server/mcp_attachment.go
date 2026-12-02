package server

import (
	_ "embed"
	"errors"
	"net/http"
	"slices"
	"time"
)

//go:embed mcp_attachment_tools.json
var mcpAttachmentSchemas []byte

// The image variant also accepts an omitted type. A failing explicit file tries both schemas.
func decodeMcpUpload(shape int, value any, path string, issues *[]string) any {
	obj := asObject(value)
	if obj == nil {
		*issues = append(*issues, `Expected { readonly "type"?: "image", ... } | { readonly "type": "file", ... }`+"\n  at "+path)
		return nil
	}
	var failures []string
	for _, id := range storageContracts.Nodes[shape].Members {
		member := storageContracts.Nodes[id]
		if slices.Contains(member.Required, "type") && obj["type"] != storageContracts.Nodes[member.Fields["type"]].Value {
			continue
		}
		var memberIssues []string
		decoded := mcpProjectObject(member, obj, path, &memberIssues)
		if len(memberIssues) == 0 {
			return decoded
		}
		failures = append(failures, memberIssues...)
	}
	*issues = append(*issues, failures...)
	return nil
}

type mcpUploadOwner struct {
	id     string
	issued time.Time
}

func (s *Server) mcpUpload(r *http.Request, caller mcpCaller, name string, args object) object {
	if _, refusal := s.mcpActiveCaller(r.Context(), caller, true); refusal != nil {
		return mcpQueueError(refusal)
	}
	owner := caller.thread
	if owner == "" {
		owner = "client:" + caller.ID
	}
	if name == "t3_attachment_discard" {
		id := rawString(args, "attachmentId")
		entry, ok := s.mcpUploadOwners.Load(id)
		if !ok || entry.(mcpUploadOwner).id != owner {
			return mcpToolFailure("invalid_request", "Only the caller that prepared a pending upload can discard it.")
		}
		s.deletePendingAttachment(id)
		s.mcpUploadOwners.Delete(id)
		return mcpToolResult("{}")
	}
	result, err := s.issueUpload(asObject(args["upload"]))
	if err != nil {
		return mcpToolFailure("orchestration_error", "The operation could not be completed.")
	}
	now := time.Now()
	s.mcpUploadOwners.Range(func(key, entry any) bool {
		if now.Sub(entry.(mcpUploadOwner).issued) > 24*time.Hour+10*time.Minute {
			s.mcpUploadOwners.CompareAndDelete(key, entry)
		}
		return true
	})
	s.mcpUploadOwners.Store(result["attachmentId"], mcpUploadOwner{owner, now})
	if origin := mcpRequestOrigin(r); origin != "" {
		result["uploadUrl"] = origin + rawString(result, "relativeUrl")
	}
	return mcpToolResult(orderedIdentityJSON(result, "attachmentId", "relativeUrl", "expiresAt", "uploadUrl"))
}

func (s *Server) resolveMcpAttachments(thread string, requested []any) ([]any, error) {
	var storedIDs []string
	for _, item := range requested {
		if id := rawString(asObject(item), "id"); pendingParts(id) == nil {
			storedIDs = append(storedIDs, id)
		}
	}
	if len(storedIDs) == 0 {
		return requested, nil
	}
	rows, err := objects(s.exportReaders, `SELECT a.value FROM orchestration_v2_projection_messages m,json_each(m.payload_json,'$.attachments') a
WHERE m.thread_id=? AND json_extract(a.value,'$.id') IN (SELECT value FROM json_each(?))
ORDER BY m.created_at,m.message_id,a.key`, thread, jsonValue(storedIDs))
	if err != nil {
		return nil, err
	}
	owned := make(map[string]object, len(rows))
	for _, row := range rows {
		owned[rawString(row, "id")] = row
	}
	items := slices.Clone(requested)
	for i, item := range items {
		id := rawString(asObject(item), "id")
		if pendingParts(id) != nil {
			continue
		}
		if owned[id] == nil {
			return nil, &mcpRefusal{"invalid_request", "Attachments must be pending uploads or already belong to the target thread."}
		}
		items[i] = owned[id]
	}
	return items, nil
}

func mcpAttachmentDispatchError(err error) error {
	var rpc *rpcFailure
	if errors.As(err, &rpc) {
		cause := asObject(rpc.value["cause"])
		switch cause["name"] {
		case "AttachmentClaimError":
			return &mcpRefusal{"orchestration_error", rawString(cause, "message")}
		case "ThreadManagementProviderInstanceDisabledError", "OrchestratorRuntimeModeAboveCeilingError", "OrchestratorProviderSelectionBusyError":
			return &mcpRefusal{"invalid_request", rawString(cause, "message")}
		}
	}
	return err
}
