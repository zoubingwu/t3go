package server

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"slices"
	"strings"

	"github.com/google/uuid"
)

//go:embed mcp_thread_send_tool.json
var mcpThreadSendSchema []byte

func (s *Server) mcpThreadSend(ctx context.Context, caller mcpCaller, args object) object {
	settings, err := s.settings()
	if err != nil {
		return mcpQueueError(err)
	}
	parent, refusal := s.mcpActiveCaller(ctx, caller, true)
	if refusal != nil {
		return mcpQueueError(refusal)
	}
	attachments := arrayField(args, "attachments")
	threadID := str(args, "threadId")
	if len(attachments) > 0 && threadID == "" {
		threadID = caller.thread
		if threadID == "" {
			return mcpToolFailure("target_required", "Pass threadId: this MCP client is not running inside a T3 thread.")
		}
	}
	if err := s.ensureLegacyTranscript(threadID); err != nil {
		return mcpQueueError(err)
	}
	t, err := threadRow(s.exportReaders, threadID)
	limits := caller.queueLimits(parent)
	if errors.Is(err, sql.ErrNoRows) || err == nil && t["deletedAt"] != nil {
		message := "Thread " + threadID + " was not found."
		if len(attachments) > 0 {
			message = "The thread was not found."
		}
		return s.mcpMissingThread(s.exportReaders, threadID, message, settings["linkedEnvironmentsEnabled"] == true && caller.Peer != 1 && (limits.link == nil || limits.link["access"] == "full-access"))
	}
	if err != nil {
		return mcpQueueError(err)
	}
	if err := limits.permit(t, false); err != nil {
		return mcpQueueError(err)
	}
	if len(attachments) > 0 {
		if t["archivedAt"] != nil {
			return mcpToolFailure("invalid_request", "Unarchive the target thread before sending attachments.")
		}
		attachments, err = s.resolveMcpAttachments(threadID, attachments)
		if err != nil {
			return mcpQueueError(err)
		}
	}
	result, err := s.sendMcpMessage(ctx, caller, limits, t, args, attachments)
	if err != nil {
		return mcpQueueError(err)
	}
	return result
}

func mcpMessageIDs(caller mcpCaller, args object, withAttachments bool) (string, string) {
	if withAttachments {
		id := "mcp:" + uuid.NewString()
		return id, id
	}
	suffix := mcpCommandSuffix(caller, "thread-send", args)
	return "message" + suffix, "command" + suffix
}

func mcpCommandSuffix(caller mcpCaller, operation string, args object) string {
	namespace := caller.namespace
	if caller.thread == "" {
		namespace = "client:" + caller.ID
	}
	key := strings.Trim(rawString(args, "clientRequestId"), jsWhitespace)
	if key == "" {
		key = uuid.NewString()
	}
	return ":mcp:" + launchIDPart(namespace) + ":" + operation + ":" + launchIDPart(key)
}

func (s *Server) sendMcpMessage(ctx context.Context, caller mcpCaller, limits queueCaller, thread, args object, attachments []any) (object, error) {
	id := rawString(thread, "id")
	if thread["archivedAt"] != nil {
		return nil, &mcpRefusal{"thread_not_sendable", "Thread " + id + " is archived and cannot receive messages."}
	}
	mid, command := mcpMessageIDs(caller, args, len(attachments) > 0)
	var steerable *string
	var replay bool
	err := s.exportReaders.QueryRow(`SELECT (SELECT run_id FROM orchestration_v2_projection_runs r
 WHERE r.thread_id=? AND r.status='running' AND EXISTS(SELECT 1 FROM orchestration_v2_projection_provider_turns p
 WHERE p.thread_id=r.thread_id AND p.run_attempt_id=json_extract(r.payload_json,'$.activeAttemptId') AND p.status='running')
 ORDER BY r.ordinal DESC LIMIT 1), EXISTS(SELECT 1 FROM orchestration_command_receipts WHERE command_id=?)`, id, command).Scan(&steerable, &replay)
	if err != nil {
		return nil, err
	}
	mode := rawString(args, "mode")
	if mode == "" {
		mode = "auto"
	}
	text := rawString(args, "message")
	if len(attachments) == 0 {
		text = strings.Trim(text, jsWhitespace)
		attachments = []any{}
	}
	if detail := outputPromptProblem(asObject(args["outputSchema"]), text, 0); detail != "" {
		return nil, &mcpRefusal{"invalid_request", detail}
	}
	explicit := mode == "steer" || mode == "restart"
	if explicit && (args["freshContext"] == true || args["outputSchema"] != nil) {
		mode, explicit = "queue", false
	}
	missingTarget := explicit && steerable == nil
	dispatch := object{"type": "start_immediately"}
	cmd := object{"type": "message.dispatch", "threadId": id, "commandId": command, "messageId": mid, "text": text, "attachments": attachments, "dispatchMode": dispatch, "createdBy": "agent", "creationSource": "mcp"}
	if mode == "queue" {
		dispatch["type"] = "queue_after_active"
		cmd["explicitQueue"] = true
	}
	if mode == "auto" {
		cmd["deliveryIntent"] = "auto"
	}
	if steerable != nil && (mode == "auto" || explicit) {
		dispatch["type"], dispatch["targetRunId"] = "steer_active", *steerable
		if mode == "restart" {
			dispatch["type"] = "restart_active"
		}
	} else if missingTarget && !replay {
		verb := "steered"
		if mode == "restart" {
			verb = "restarted"
		}
		return nil, &mcpRefusal{"thread_not_sendable", "Thread " + id + " has no running turn that can be " + verb + ". Send with mode: \"auto\" or \"queue\" to start a new turn there."}
	}
	files, err := s.claimAttachments(cmd, attachments, false)
	if err != nil {
		return nil, mcpAttachmentDispatchError(err)
	}
	if !missingTarget && dispatch["type"] != "steer_active" {
		if err := s.restoreSendWorkspace(ctx, thread); err != nil {
			var received bool
			if cause := s.exportReaders.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM orchestration_command_receipts WHERE command_id=?)", command).Scan(&received); cause != nil {
				files.release()
				return nil, cause
			}
			if !received {
				files.release()
				return nil, &mcpRefusal{"thread_not_sendable", "Couldn't recreate the missing workspace of thread " + id + ", so the message was not sent. " + err.Error()}
			}
		}
	}
	if caller.thread != "" {
		cmd["senderThreadId"] = caller.thread
	} else if caller.linkedSender != nil && len(attachments) == 0 {
		cmd["linkedSender"] = caller.linkedSender
	}
	if args["freshContext"] == true {
		cmd["freshContext"] = true
	}
	if args["outputSchema"] != nil {
		cmd["outputSchema"] = args["outputSchema"]
	}
	if s.policy != nil {
		if ceiling := rawString(asObject(s.policy.data["limits"]), "maxRuntimeMode"); ceiling != "" && slices.Index(mcpRuntimeModes, ceiling) < slices.Index(mcpRuntimeModes, limits.mode) {
			limits.mode = ceiling
		}
	}
	if _, err := s.beginClaimedTurn(cmd, &limits, files); err != nil {
		var refusal *mcpRefusal
		if errors.As(err, &refusal) {
			return nil, err
		}
		if len(attachments) > 0 {
			return nil, mcpAttachmentDispatchError(err)
		}
		return nil, &mcpRefusal{"orchestration_error", "Unable to send to thread " + id + ": " + err.Error()}
	}
	var run, status string
	var task, intent *string
	err = s.exportReaders.QueryRow(`SELECT r.run_id,r.status,json_extract(r.payload_json,'$.delegatedTaskId'),
 (SELECT json_extract(i.payload_json,'$.inputIntent') FROM orchestration_v2_projection_turn_items i WHERE i.thread_id=m.thread_id
 AND i.type='user_message' AND json_extract(i.payload_json,'$.messageId')=m.message_id ORDER BY i.ordinal LIMIT 1)
 FROM orchestration_v2_projection_messages m JOIN orchestration_v2_projection_runs r ON r.run_id=m.run_id AND r.thread_id=m.thread_id WHERE m.thread_id=? AND m.message_id=?`, id, mid).Scan(&run, &status, &task, &intent)
	if errors.Is(err, sql.ErrNoRows) || err == nil && intent == nil && status != "queued" {
		return nil, &mcpRefusal{"orchestration_error", "Message " + mid + " was accepted on thread " + id + " without a durable run projection."}
	}
	if err != nil {
		return nil, err
	}
	result := object{"threadId": id, "messageId": mid, "runId": run, "status": status}
	if len(attachments) > 0 {
		return mcpToolResult(orderedIdentityJSON(result, "threadId", "messageId", "runId", "status")), nil
	}
	delivery := "queued"
	if intent != nil && *intent != "queued_turn" {
		if *intent == "turn_start" {
			delivery = "started"
		} else if mode == "restart" {
			delivery = "restarted"
		} else {
			delivery = "steered"
		}
	}
	result["delivery"] = delivery
	result["link"] = s.mcpThreadLink(caller, id, rawString(thread, "title"))
	if task != nil {
		result["taskId"] = *task
	}
	return mcpToolResult(orderedIdentityJSON(result, "threadId", "link", "messageId", "runId", "taskId", "status", "delivery")), nil
}

// Paired escape sequences are Unicode scalars after canonicalization. A
// remaining surrogate escape would collide with a literal replacement rune.
func mcpUnpairedKey(raw []byte) bool {
	key := canonicalJSONString(raw)
	for i := 1; i < len(key)-1; i++ {
		if key[i] != '\\' {
			continue
		}
		i++
		if key[i] == 'u' && i+4 < len(key) && key[i+1] == 'd' && strings.ContainsRune("89abcdef", rune(key[i+2])) {
			return true
		}
	}
	return false
}
