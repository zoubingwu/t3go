package server

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
)

//go:embed mcp_thread_interrupt_tool.json
var mcpThreadInterruptSchema []byte

func interruptReply(thread string, run any, status string) object {
	return mcpToolResult(orderedIdentityJSON(object{"threadId": thread, "runId": run, "status": status}, "threadId", "runId", "status"))
}

func (s *Server) mcpThreadInterrupt(ctx context.Context, caller mcpCaller, args object) object {
	parent, refused := s.mcpActiveCaller(ctx, caller, true)
	if refused != nil {
		return mcpQueueError(refused)
	}
	id := rawString(args, "threadId")
	if err := s.ensureLegacyTranscript(id); err != nil {
		return mcpQueueError(mcpReadFailure(id))
	}
	t, err := s.mcpCallingThread(ctx, id)
	limits := caller.queueLimits(parent)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (t == nil || t["deletedAt"] != nil) {
		return s.mcpMissingThread(s.exportReaders, id, "Thread "+id+" was not found.", s.linksEnabled() && caller.Peer != 1 && (limits.link == nil || limits.link["access"] == "full-access"))
	}
	if err != nil {
		return mcpQueueError(mcpReadFailure(id))
	}
	if err := limits.permit(t, false); err != nil {
		return mcpQueueError(err)
	}
	reason := "Stopped by an agent"
	if r, ok := args["reason"].(string); ok {
		reason += ": " + r
	}
	if args["stop"] == true {
		command := "command" + mcpCommandSuffix(caller, "thread-stop", args)
		return s.mcpStopThread(ctx, id, command, reason, limits)
	}
	run, active, err := s.mcpInterruptRuns(ctx, id, rawString(args, "runId"))
	if err != nil {
		return mcpQueueError(mcpReadFailure(id))
	}
	kind := "run.interrupt"
	if explicit := rawString(args, "runId"); explicit != "" {
		switch {
		case run == nil:
			return mcpToolFailure("run_not_found", "Run "+explicit+" does not belong to thread "+id+".")
		case waitRunEnded(rawString(run, "status")):
			return interruptReply(id, explicit, rawString(run, "status"))
		case run["status"] == "queued":
			kind = "queued-run.cancel"
		case active["id"] != explicit:
			return mcpToolFailure("thread_not_interruptible", "Run "+explicit+" is not currently interruptible.")
		}
	} else {
		run = active
		if run == nil {
			return interruptReply(id, nil, "no_active_run")
		}
	}
	cmd := object{"type": kind, "threadId": id, "commandId": "command" + mcpCommandSuffix(caller, "thread-interrupt", args), "runId": run["id"]}
	if kind == "run.interrupt" {
		cmd["reason"] = reason
	}
	if _, err := s.changeThreadAs(cmd, &limits); err != nil {
		var refused *mcpRefusal
		if errors.As(err, &refused) {
			return mcpQueueError(refused)
		}
		return mcpToolFailure("orchestration_error", "Unable to interrupt thread "+id+": "+err.Error())
	}
	return interruptReply(id, run["id"], "interrupt_requested")
}

func (s *Server) mcpInterruptRuns(ctx context.Context, thread, requested string) (run, active object, err error) {
	tx, err := s.exportReaders.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	runs, err := storedObjects(tx, "OrchestrationV2RunJson", "SELECT payload_json FROM orchestration_v2_projection_runs WHERE thread_id=? ORDER BY ordinal", thread)
	if err != nil {
		return nil, nil, err
	}
	if _, err = storedObjects(tx, "OrchestrationV2ProviderTurnJson", "SELECT payload_json FROM orchestration_v2_projection_provider_turns WHERE thread_id=?", thread); err != nil {
		return nil, nil, err
	}
	for _, r := range runs {
		if r["id"] == requested {
			run = r
		}
		if interruptibleStart(r) || r["status"] == "waiting" {
			active = r
		}
	}
	return run, active, tx.Commit()
}

func (s *Server) mcpStopThread(ctx context.Context, id, command, reason string, limits queueCaller) object {
	cmd := object{"type": "thread.stop", "threadId": id, "commandId": command, "reason": reason}
	_, err := s.changeThreadAs(cmd, &limits)
	if err == nil {
		err = s.stopDelegatedTree(id, command, reason, map[string]bool{})
	}
	if err != nil {
		var refused *mcpRefusal
		if errors.As(err, &refused) {
			return mcpQueueError(refused)
		}
		return mcpToolFailure("orchestration_error", "Unable to stop thread "+id+".")
	}
	var run string
	err = s.exportReaders.QueryRowContext(ctx, `SELECT json_extract(metadata_json,'$.runId') FROM orchestration_events
 WHERE command_id=? AND stream_id=? AND ((event_type='run.updated' AND json_extract(payload_json,'$.status')='interrupted')
 OR (event_type='turn-item.updated' AND json_extract(payload_json,'$.type')='run_interrupt_request'
 AND json_extract(payload_json,'$.providerTurnId') IS NOT NULL)) ORDER BY sequence LIMIT 1`, command, id).Scan(&run)
	if errors.Is(err, sql.ErrNoRows) {
		return interruptReply(id, nil, "no_active_run")
	}
	if err != nil {
		return mcpToolFailure("orchestration_error", "Unable to stop thread "+id+".")
	}
	return interruptReply(id, run, "interrupt_requested")
}
