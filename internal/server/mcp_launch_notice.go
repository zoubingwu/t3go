package server

import (
	"cmp"
	"context"
	"encoding/json"
	"time"
)

const launchNoticeTimeout = 24 * time.Hour

func mcpNoticeResult(reply object) object {
	raw, _ := reply["structuredContent"].(json.RawMessage)
	var result object
	if json.Unmarshal(raw, &result) != nil {
		return nil
	}
	return result
}

// The caller's HTTP request ends as soon as launch returns. A server restart
// cancels outstanding notices, just as losing the link ends a remote wait.
func (s *Server) watchLaunch(caller mcpCaller, environment string, reply object) {
	launch := mcpNoticeResult(reply)
	thread, run := rawString(launch, "threadId"), rawString(launch, "runId")
	if thread == "" || run == "" {
		return
	}
	if environment == s.id {
		environment = ""
	}
	s.jobs.Go(func() {
		ctx, cancel := context.WithTimeout(s.ctx, launchNoticeTimeout)
		defer cancel()
		var result object
		if environment == "" {
			q := threadWaitQuery{thread: thread, run: run, delegated: true}
			var err error
			result, err = q.wait(ctx, s, launchNoticeTimeout)
			if err != nil {
				if ctx.Err() == nil {
					s.log.Warn("launch wait failed", "thread", thread, "error", err)
				}
				return
			}
		} else {
			result = s.waitLinkedLaunch(ctx, caller, environment, thread, run)
		}
		status := cmp.Or(rawString(asObject(result["resultRun"]), "status"), rawString(result, "status"))
		if ctx.Err() != nil || result["timedOut"] != false || status == "" {
			return
		}
		key := cmp.Or(environment, "here") + ":" + thread + ":" + run
		where := ""
		if environment != "" {
			where = " environmentId " + environment
		}
		text := "The thread you launched, " + cmp.Or(rawString(launch, "link"), thread) + ", ended: " + status + ". Read it with t3_thread_read threadId " + thread + where + "."
		if err := s.deliverLaunchNotice(ctx, caller.thread, key, text, status); err != nil && ctx.Err() == nil {
			s.log.Warn("launch notification failed", "thread", caller.thread, "error", err)
		}
	})
}

func (s *Server) waitLinkedLaunch(ctx context.Context, caller mcpCaller, environment, thread, run string) object {
	args := object{"threadId": thread, "runId": run, "untilDelegatedWorkSettled": true, "timeoutMs": 45000}
	for {
		reply := s.forwardMcpTool(ctx, caller, "t3_thread_wait", environment, args)
		result := mcpNoticeResult(reply)
		if result["timedOut"] != true {
			return result
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Second):
		}
	}
}

func (s *Server) deliverLaunchNotice(ctx context.Context, caller, key, text, status string) error {
	lock := s.lockQueue(caller)
	defer lock.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	thread, err := threadRow(tx, caller)
	if err != nil || thread["archivedAt"] != nil || thread["deletedAt"] != nil || handoffWriteRefusal(asObject(thread["handoff"])) != "" {
		return err
	}
	// Launch retries can finish concurrently. Record the receipt and message atomically.
	command := sidebarCommand{id: "server:launch-notice:" + key, thread: caller, op: "message.dispatch"}
	if replay, err := command.replay(tx); err != nil || replay != nil {
		return err
	}
	seq, err := threadSequence(tx, caller)
	if err != nil {
		return err
	}
	outcome := "unknown"
	switch status {
	case "completed", "failed":
		outcome = status
	case "cancelled", "interrupted":
		outcome = "cancelled"
	}
	notice := object{"source": object{"kind": "system"}, "outcome": outcome, "summary": "Launched thread " + status}
	return s.commitServerNotice(tx, command, now(), seq, "message:launch-notice:"+key, text, notice)
}
