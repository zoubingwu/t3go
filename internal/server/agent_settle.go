package server

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"
)

// A request from the running agent must return to the model before the thread can settle.
func (s *Server) settleAfterAgentRun(thread, run, requested string) {
	ctx, cancel := context.WithTimeout(s.ctx, 24*time.Hour)
	defer cancel()
	sub := &streamSubscription{topic: "thread/" + thread, wake: make(chan struct{}, 1)}
	s.mu.Lock()
	s.subs[sub] = struct{}{}
	s.mu.Unlock()
	defer func() { s.mu.Lock(); delete(s.subs, sub); s.mu.Unlock() }()
	for ctx.Err() == nil {
		done, err := s.tryAgentSettlement(ctx, thread, run, requested)
		if done || err != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-sub.wake:
		}
	}
}

func (s *Server) tryAgentSettlement(ctx context.Context, thread, run, requested string) (bool, error) {
	tx, err := s.exportReaders.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var status string
	var ordinal int
	err = tx.QueryRowContext(ctx, "SELECT status,ordinal FROM orchestration_v2_projection_runs WHERE thread_id=? AND run_id=?", thread, run).Scan(&status, &ordinal)
	if err != nil {
		return true, err
	}
	if status != "completed" {
		return waitRunEnded(status), nil
	}

	var superseded bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_turn_items
    WHERE thread_id=?1 AND run_id=?2 AND type='user_message' AND json_extract(payload_json,'$.inputIntent') IN ('steer','promoted_queued_to_steer') AND json_extract(payload_json,'$.completedAt')>=?3)
    OR EXISTS(SELECT 1 FROM orchestration_v2_projection_threads t,json_each(t.payload_json,'$.pullRequests') pr
    WHERE t.thread_id=?1 AND json_extract(pr.value,'$.watch.startedAt')>=?3)`, thread, run, requested).Scan(&superseded)
	if err != nil || superseded {
		return true, err
	}
	latest, wait, err := agentSettlementFollowups(tx, thread, run, ordinal)
	if err != nil || latest == "" {
		return !wait, err
	}
	sequence, err := threadSequence(tx, thread)
	if err != nil {
		return true, err
	}
	if err = tx.Commit(); err != nil {
		return true, err
	}
	_, err = s.changeThreadSidebar(object{"type": "thread.settle", "threadId": thread, "commandId": "server:settle-after-run:" + run + ":" + strconv.FormatInt(sequence, 10), "expectedLatestRunId": latest})
	var refusal *rpcFailure
	if errors.As(err, &refusal) {
		return false, nil
	}
	return true, err
}

// A new user message keeps the thread open. Automatic follow-ups may complete first.
func agentSettlementFollowups(tx *sql.Tx, thread, run string, ordinal int) (latest string, wait bool, err error) {
	rows, err := tx.Query(`SELECT r.run_id,r.status,json_extract(r.payload_json,'$.startedAt') IS NULL AND json_extract(r.payload_json,'$.restartContinuationOfRunId') IS NULL,
    m.run_id IS ?3, (m.message_id IS NOT NULL AND (json_extract(m.payload_json,'$.notification') IS NOT NULL OR json_extract(m.payload_json,'$.delegatedCompletion') IS NOT NULL)),
    EXISTS(SELECT 1 FROM orchestration_v2_projection_messages u WHERE u.thread_id=r.thread_id AND u.run_id=r.run_id AND u.role='user' AND json_extract(u.payload_json,'$.notification') IS NULL AND json_extract(u.payload_json,'$.delegatedCompletion') IS NULL)
    FROM orchestration_v2_projection_runs r LEFT JOIN orchestration_v2_projection_messages m ON m.message_id=json_extract(r.payload_json,'$.userMessageId')
    WHERE r.thread_id=?1 AND r.ordinal>?2 ORDER BY r.ordinal`, thread, ordinal, run)
	if err != nil {
		return "", false, err
	}
	defer rows.Close()
	latest = run
	for rows.Next() {
		var status string
		var unstarted, steered, automatic, userMessage bool
		if err := rows.Scan(&latest, &status, &unstarted, &steered, &automatic, &userMessage); err != nil {
			return "", false, err
		}
		if status == "cancelled" && steered {
			continue
		}
		if !automatic || userMessage {
			return "", false, nil
		}
		if status == "queued" || status == "completed" || status == "cancelled" && unstarted {
			continue
		}
		if waitRunEnded(status) {
			return "", false, nil
		}
		wait = true
	}
	if wait {
		latest = ""
	}
	return latest, wait, rows.Err()
}
