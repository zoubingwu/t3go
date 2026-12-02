package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"
)

const forceStopReason = "Force stopped by user"

func (s *Server) forceStopThread(ctx context.Context, input object) (object, error) {
	thread := rawString(input, "threadId")
	lock := s.lockQueue(thread)
	target, others, err := s.commitForceStop(ctx, thread, rawString(input, "runId"))
	var done <-chan struct{}
	if err == nil {
		s.mu.Lock()
		if t := s.runs[thread]; t != nil && t.id == target {
			t.cancel()
			done = t.done
		}
		s.mu.Unlock()
	}
	lock.Unlock()
	if err != nil {
		var failure *rpcFailure
		if errors.As(err, &failure) {
			return nil, failure
		}
		return nil, &rpcFailure{object{"_tag": "OrchestrationV2ForceStopThreadError", "threadId": thread, "cause": threadReadFailureCause(thread, err)}}
	}
	s.signalStream("thread/"+thread, false)
	s.signalStream("shell", false)
	outcome := "released"
	if len(others) > 0 {
		outcome = "shared"
	} else if done != nil {
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			outcome = "releasing"
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return object{"outcome": outcome, "sharedWithThreadIds": others}, nil
}

func (s *Server) commitForceStop(ctx context.Context, thread, requested string) (string, []string, error) {
	state := &s.codexSession
	state.mu.Lock()
	defer state.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", nil, err
	}
	defer tx.Rollback()
	t, err := threadRow(tx, thread)
	if err != nil {
		return "", nil, err
	}
	runs, err := storedObjects(tx, "OrchestrationV2RunJson", `SELECT payload_json FROM orchestration_v2_projection_runs WHERE thread_id=? AND status!='queued'
	ORDER BY (status IN ('preparing','starting','running','waiting')) DESC,ordinal DESC LIMIT 1`, thread)
	if err != nil {
		return "", nil, err
	}
	var run object
	if len(runs) > 0 {
		run = runs[0]
	}
	id := rawString(run, "id")
	if requested != "" && requested != id {
		return "", nil, &rpcFailure{object{"_tag": "OrchestrationV2ForceStopThreadError", "threadId": thread, "reason": "superseded"}}
	}
	ts := now()
	c := sidebarCommand{thread: thread, id: fmt.Sprintf("server:force-stop:%s:%d", id, time.Now().UnixMilli()), op: "thread.background-work.settle", control: &runControl{}}
	if run != nil {
		if err := c.settleForceStop(tx, t, run, ts); err != nil {
			return "", nil, err
		}
	}
	sessions, err := state.settleForceStopSessions(tx, thread, ts)
	if err != nil {
		return "", nil, err
	}
	if err := tx.Commit(); err != nil {
		return "", nil, err
	}
	for _, sid := range sessions.released {
		delete(state.open, sid)
	}
	for _, owner := range sessions.notify {
		s.signalStream("thread/"+owner, false)
	}
	c.control.notifyChildren(s)
	return id, sessions.shared, nil
}

func (c sidebarCommand) settleForceStop(tx *sql.Tx, thread, run object, ts string) error {
	active := interruptibleStart(run) || run["status"] == "waiting"
	var providerTurn string
	err := tx.QueryRow(`SELECT provider_turn_id FROM orchestration_v2_projection_provider_turns WHERE thread_id=? AND run_attempt_id=? AND (NOT ? OR status='running') ORDER BY ordinal DESC LIMIT 1`, c.thread, run["activeAttemptId"], active).Scan(&providerTurn)
	var changes []threadChange
	switch {
	case err == nil:
		changes, err = c.settleStoppedTurn(tx, providerTurn, ts, forceStopReason)
	case errors.Is(err, sql.ErrNoRows):
		if !active {
			return nil
		}
		c.op = "run.interrupt"
		var detail string
		changes, detail, err = c.stopQueue(tx, thread, object{"runId": run["id"], "reason": forceStopReason}, ts)
		if err == nil && detail != "" {
			return errors.New(detail)
		}
	}
	if err != nil {
		return err
	}
	seq, err := threadSequence(tx, c.thread)
	if err != nil {
		return err
	}
	_, err = c.recordChanges(tx, changes, ts, seq)
	return err
}

type forceStopSessions struct {
	shared, released, notify []string
}

func (state *codexSessionState) settleForceStopSessions(tx *sql.Tx, thread, ts string) (*forceStopSessions, error) {
	sessions, err := storedObjects(tx, "OrchestrationV2ProviderSessionJson", boundSessionsSQL, thread)
	if err != nil {
		return nil, err
	}
	result := &forceStopSessions{shared: []string{}}
	for _, session := range sessions {
		sid := rawString(session, "id")
		if !state.open[sid] || !liveSession(session) {
			continue
		}
		working, err := otherSessionWorkers(tx, sid, thread)
		if err != nil {
			return nil, err
		}
		if len(working) > 0 {
			for _, owner := range working {
				if !slices.Contains(result.shared, owner) {
					result.shared = append(result.shared, owner)
				}
			}
			if err := storeSystemThreadChange(tx, thread, detachSession(session, forceStopReason, ts)); err != nil {
				return nil, err
			}
			continue
		}
		session["status"], session["lastError"], session["updatedAt"] = "stopped", nil, ts
		delete(session, "startupPhase")
		delete(session, "extensionStatuses")
		owners, err := codexSessionOwners(tx, sid)
		if err != nil {
			return nil, err
		}
		for _, owner := range owners {
			if owner != thread && !slices.Contains(result.notify, owner) {
				result.notify = append(result.notify, owner)
			}
			if err := storeSystemThreadChange(tx, owner, threadChange{"provider-session.updated", ts, session, changeMeta(nil, nil, session["providerInstanceId"], session["driver"]), nil}); err != nil {
				return nil, err
			}
		}
		result.released = append(result.released, sid)
	}
	return result, nil
}

func otherSessionWorkers(tx *sql.Tx, session, thread string) ([]string, error) {
	rows, err := tx.Query(`SELECT b.thread_id FROM orchestration_v2_projection_provider_session_bindings b
	WHERE b.provider_session_id=? AND b.thread_id!=? AND (
		EXISTS (SELECT 1 FROM orchestration_v2_projection_runs r WHERE r.thread_id=b.thread_id AND r.status IN ('starting','running','preparing','waiting'))
		OR EXISTS (SELECT 1 FROM orchestration_v2_projection_provider_threads p WHERE p.thread_id=b.thread_id AND json_array_length(p.payload_json,'$.pendingBackgroundTasks')>0)
	) ORDER BY b.rowid`, session, thread)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
