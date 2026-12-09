package server

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/google/uuid"
)

//go:embed mcp_pull_link_tools.json
var mcpPullLinkSchemas []byte

//go:embed mcp_transfer_tools.json
var mcpTransferSchemas []byte

//go:embed mcp_queue_tool.json
var mcpQueueSchema []byte

var mcpThreadTools = sync.OnceValue(func() []object {
	var catalogue []object
	if err := json.Unmarshal(mcpScheduleSchemas, &catalogue); err != nil {
		panic(err)
	}
	for _, schema := range [][]byte{mcpThreadListSchema, mcpThreadReadSchema, mcpThreadUpdateSchema, mcpThreadSendSchema, mcpThreadWaitSchema, mcpThreadInterruptSchema, mcpScheduledRunSchema, mcpThreadOrganizeSchema, mcpThreadSearchSchema, mcpThreadConfigureSchema, mcpThreadTransferSchema, mcpPendingRequestSchema, mcpQueueSchema} {
		var tool object
		if err := json.Unmarshal(schema, &tool); err != nil {
			panic(err)
		}
		catalogue = append(catalogue, tool)
	}
	var attachments []object
	if err := json.Unmarshal(mcpAttachmentSchemas, &attachments); err != nil {
		panic(err)
	}
	catalogue = append(catalogue, attachments...)
	var launch object
	if err := json.Unmarshal(mcpThreadLaunchSchema, &launch); err != nil {
		panic(err)
	}
	catalogue = append(catalogue, launch)
	var transfers []object
	if err := json.Unmarshal(mcpTransferSchemas, &transfers); err != nil {
		panic(err)
	}
	catalogue = append(catalogue, transfers...)
	catalogue = append(catalogue, mcpProjectTools()...)
	var environmentSettings []object
	if err := json.Unmarshal(mcpEnvironmentSettingsSchemas, &environmentSettings); err != nil {
		panic(err)
	}
	catalogue = append(catalogue, environmentSettings...)
	var management []object
	if err := json.Unmarshal(mcpServerManagementSchemas, &management); err != nil {
		panic(err)
	}
	catalogue = append(catalogue, management...)
	var themeTools []object
	if err := json.Unmarshal(mcpThemeSchemas, &themeTools); err != nil {
		panic(err)
	}
	catalogue = append(catalogue, themeTools...)
	var worktrees object
	if err := json.Unmarshal(mcpWorktreeListSchema, &worktrees); err != nil {
		panic(err)
	}
	catalogue = append(catalogue, worktrees)
	var links []object
	if err := json.Unmarshal(mcpPullLinkSchemas, &links); err != nil {
		panic(err)
	}
	catalogue = append(catalogue, links...)
	var linkedPulls object
	if err := json.Unmarshal(mcpThreadPullsSchema, &linkedPulls); err != nil {
		panic(err)
	}
	return append(catalogue, linkedPulls)
})

// Legacy MCP only publishes object-root output schemas.
func mcpCatalogue(tools []object, stateless bool) []object {
	if stateless {
		return tools
	}
	list := slices.Clone(tools)
	for i, t := range list {
		if asObject(t["outputSchema"])["type"] != "object" {
			list[i] = maps.Clone(t)
			delete(list[i], "outputSchema")
		}
	}
	return list
}

type mcpRefusal struct{ code, message string }

func (e *mcpRefusal) Error() string { return e.message }

func mcpQueueError(err error) object {
	var refused *mcpRefusal
	if errors.As(err, &refused) {
		return mcpToolFailure(refused.code, refused.message)
	}
	var rpc *rpcFailure
	if errors.As(err, &rpc) {
		cause := asObject(rpc.value["cause"])
		if reason := rawString(cause, "cause"); reason != "" {
			return mcpToolFailure("orchestration_error", queueText(reason, 1000))
		}
	}
	return mcpToolFailure("orchestration_error", "The operation could not be completed.")
}

func queueText(text string, limit int) string {
	count := 0
	for i := range text {
		if count == limit {
			return text[:i]
		}
		count++
	}
	return text
}

func mcpQueueEntry(run, msg object, limit int) string {
	text := rawString(msg, "text")
	prefix := queueText(text, limit)
	entry := object{"queuedRunId": run["id"], "text": prefix, "truncated": prefix != text}
	return orderedIdentityJSON(entry, "queuedRunId", "text", "truncated")
}

func readMcpQueue(tx *sql.Tx, id string, args object) (object, error) {
	const queued = "FROM orchestration_v2_projection_runs WHERE thread_id=? AND status='queued'"
	runs, err := storedObjects(tx, "OrchestrationV2RunJson", "SELECT payload_json "+queued+" ORDER BY ordinal", id)
	if err != nil {
		return nil, err
	}
	msgs, err := storedObjects(tx, "OrchestrationV2ConversationMessageJson", `SELECT payload_json
 FROM orchestration_v2_projection_messages WHERE thread_id=? AND message_id IN (
 SELECT json_extract(payload_json,'$.userMessageId') `+queued+")", id, id)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]object, len(msgs))
	for _, m := range msgs {
		byID[rawString(m, "id")] = m
	}
	if args["action"] == "read" {
		if args["queuedRunId"] == nil {
			return nil, missingQueueField("queuedRunId")
		}
		run := recordWithField(runs, "id", str(args, "queuedRunId"))
		message := byID[rawString(run, "userMessageId")]
		if run == nil || message == nil {
			return nil, &mcpRefusal{"invalid_request", "The queued message was not found."}
		}
		return mcpToolResult(mcpQueueEntry(run, message, 16000)), nil
	}
	runs = queueDeliveryOrder(runs, byID)
	start, limit := 0, 20
	if n, ok := args["cursor"].(float64); ok {
		start = int(min(n, float64(len(runs))))
	}
	if n, ok := args["limit"].(float64); ok {
		limit = int(min(n, 100))
	}
	end := min(len(runs), start+limit)
	items := make([]string, 0, end-start)
	for _, run := range runs[start:end] {
		if msg := byID[rawString(run, "userMessageId")]; msg != nil {
			items = append(items, mcpQueueEntry(run, msg, 1000))
		}
	}
	var cursor any
	if end < len(runs) {
		cursor = end
	}
	return mcpToolResult(`{"items":[` + strings.Join(items, ",") + `],"nextCursor":` + jsJSON(cursor) + "}"), nil
}

func missingQueueField(key string) *mcpRefusal {
	return &mcpRefusal{"invalid_request", "This action needs `" + key + "`."}
}

type queueCaller struct {
	mode, interaction string
	link              object
}

var mcpRuntimeModes = []string{"approval-required", "auto-accept-edits", "auto", "full-access"}

func (c mcpCaller) queueLimits(thread object) queueCaller {
	if thread != nil {
		return queueCaller{rawString(thread, "runtimeMode"), rawString(thread, "interactionMode"), effectiveLinkOrigin(thread)}
	}
	mode := c.Ceiling
	if mode == "" {
		mode = "approval-required"
	}
	if c.limitMode != "" && slices.Index(mcpRuntimeModes, c.limitMode) < slices.Index(mcpRuntimeModes, mode) {
		mode = c.limitMode
	}
	limits := queueCaller{mode: mode, interaction: "default"}
	if c.limitInteraction == "plan" {
		limits.interaction = "plan"
	}
	if c.Peer == 1 {
		limits.link = object{"label": c.label, "access": c.Ceiling, "sessionId": c.ID}
	}
	return limits
}

func (c *queueCaller) forbidsParkedSteer() bool {
	return c != nil && (c.mode != "full-access" || c.interaction != "default")
}

func (c queueCaller) permit(thread object, recheck bool) error {
	mode, interaction := rawString(thread, "runtimeMode"), rawString(thread, "interactionMode")
	code := ""
	if slices.Index(mcpRuntimeModes, mode) > slices.Index(mcpRuntimeModes, c.mode) {
		code = "runtime_mode_escalation_denied"
	} else if interaction == "default" && c.interaction == "plan" {
		code = "interaction_mode_escalation_denied"
	}
	id := rawString(thread, "id")
	if code != "" {
		if recheck {
			return &mcpRefusal{code, fmt.Sprintf("Thread %s now runs in %s/%s mode, above this caller's. Its user changed it while this call ran.", id, mode, interaction)}
		}
		return &mcpRefusal{code, fmt.Sprintf("Thread %q runs in %s/%s, above this caller's %s/%s limit. For linked calls, this limit is also capped by the link's approved access. This call does not create an approval request. Have the user act directly in the target thread through an authorized client.", id, mode, interaction, c.mode, c.interaction)}
	}
	if c.link != nil && c.link["access"] != "full-access" && c.link["sessionId"] != effectiveLinkOrigin(thread)["sessionId"] {
		return &mcpRefusal{"capability_denied", "This work was started from " + rawString(c.link, "label") + " through a linked environment, so it may change only threads that link started. A link paired with full access is not limited this way."}
	}
	return nil
}

func (c queueCaller) checkWrite(tx *sql.Tx, input object) error {
	thread, err := threadRow(tx, rawString(input, "threadId"))
	if err != nil {
		return err
	}
	if err = c.permit(thread, true); err != nil {
		return err
	}
	if input["type"] == "queued-run.edit" && signOutPrompt(input, "text") {
		rows, err := queuedSignOutMessages(tx, input["threadId"], input["runId"])
		if err != nil {
			return err
		}
		if len(rows) == 0 || len(arrayField(rows[0], "attachments")) == 0 {
			return &mcpRefusal{"invalid_request", "A queued message cannot be edited into a provider sign-out."}
		}
	}
	return nil
}

func (s *Server) mcpQueue(ctx context.Context, args object, caller mcpCaller) object {
	action := rawString(args, "action")
	write := action != "list" && action != "read"
	settings, err := s.settings()
	if err != nil {
		return mcpQueueError(err)
	}
	if write && caller.thread == "" && !slices.Contains(caller.Scopes, "orchestration:operate") {
		return mcpToolFailure("capability_denied", "This tool changes the environment, and this MCP client was approved for read-only access.")
	}
	var source object
	if caller.thread != "" {
		source, err = s.mcpCallingThread(ctx, caller.thread)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (source == nil || source["deletedAt"] != nil) {
			return mcpToolFailure("thread_not_found", "The calling thread was not found.")
		}
		if err != nil {
			return mcpQueueError(err)
		}
		if write && !caller.liveThread(source) {
			return mcpToolFailure("parent_not_active", "The calling provider no longer owns an active thread run.")
		}
	}
	limits := caller.queueLimits(source)
	id := str(args, "threadId")
	if id == "" {
		id = caller.thread
	}
	var target object
	if id != "" {
		target, err = s.mcpCallingThread(ctx, id)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return mcpQueueError(err)
		}
		if target["deletedAt"] != nil {
			target = nil
		}
		if write && target != nil && id != caller.thread {
			if err := limits.permit(target, false); err != nil {
				return mcpQueueError(err)
			}
		}
	}
	if write {
		for _, key := range []string{"queuedRunId", map[string]string{"edit": "text", "promote_to_steer": "targetRunId", "reorder": "beforeRunId"}[action]} {
			if _, present := args[key]; key != "" && (!present || key != "beforeRunId" && args[key] == nil) {
				return mcpQueueError(missingQueueField(key))
			}
		}
	}
	if id == "" {
		return mcpToolFailure("target_required", "Pass threadId: this MCP client is not running inside a T3 thread.")
	}
	if target == nil {
		showLinks := settings["linkedEnvironmentsEnabled"] == true && caller.Peer != 1 && (limits.link == nil || limits.link["access"] == "full-access")
		return s.mcpMissingThread(s.exportReaders, id, "The thread was not found.", showLinks)
	}
	if !write {
		tx, err := s.exportReaders.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return mcpQueueError(err)
		}
		defer tx.Rollback()
		result, err := readMcpQueue(tx, id, args)
		if err != nil {
			return mcpQueueError(err)
		}
		return result
	}
	cmd := object{"commandId": "mcp:" + uuid.NewString(), "threadId": id, "type": "queued-run." + action, "runId": str(args, "queuedRunId")}
	switch action {
	case "edit":
		cmd["text"] = args["text"]
	case "reorder":
		cmd["beforeRunId"] = nil
		if args["beforeRunId"] != nil {
			cmd["beforeRunId"] = str(args, "beforeRunId")
		}
	case "promote_to_steer":
		cmd["type"], cmd["queuedRunId"], cmd["targetRunId"] = queuePromote, cmd["runId"], str(args, "targetRunId")
		delete(cmd, "runId")
	}
	limits.mode = s.policy.clampMode(limits.mode)
	result, err := s.changeThreadAs(cmd, &limits)
	if err != nil {
		return mcpQueueError(err)
	}
	return mcpToolResult(orderedIdentityJSON(result, "sequence"))
}
