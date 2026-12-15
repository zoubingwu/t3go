package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

const applyThreadTitle = "provider-session.apply-thread-title"

type providerEffect struct {
	Type                string `json:"type"`
	Session             string `json:"providerSessionId,omitempty"`
	Title               string `json:"title,omitempty"`
	Thread              string `json:"providerThreadId,omitempty"`
	Model               object `json:"modelSelection,omitempty"`
	Detail              any    `json:"detail,omitempty"`
	RevokeMcpCredential bool   `json:"revokeMcpCredential,omitempty"`
}

func enqueueSessionDetach(tx *sql.Tx, c sidebarCommand, p object) error {
	request := providerEffect{Type: "provider-session.detach", Session: rawString(p, "providerSessionId"), Detail: p["reason"], RevokeMcpCredential: c.op == "thread.delete" || c.op == "thread.archive"}
	return enqueueProviderEffect(tx, c, &request, ":"+request.Session, now())
}

func enqueueProviderEffect(tx *sql.Tx, c sidebarCommand, request *providerEffect, suffix, ts string) error {
	return enqueueLocalEffect(tx, c, request.Type, request, suffix, ts)
}
func enqueueLocalEffect(tx *sql.Tx, c sidebarCommand, kind string, request any, suffix, ts string) error {
	return insertLocalEffect(tx, c, kind, request, "effect:"+c.id+":"+kind+suffix, ts)
}

func insertLocalEffect(tx *sql.Tx, c sidebarCommand, kind string, request any, id, ts string) error {
	_, err := tx.Exec(`INSERT INTO orchestration_v2_effect_outbox(effect_id,command_id,thread_id,effect_type,payload_json,status,attempt_count,available_at,created_at,updated_at)
	VALUES(?,?,?,?,?,'pending',0,?,?,?) ON CONFLICT(effect_id) DO NOTHING`, id, c.id, c.thread, kind, jsonValue(request), ts, ts, ts)
	return err
}

const settleDetachRow = `c.effect_type IN ('provider-session.detach','provider-session.apply-model-selection') AND c.command_id IN (SELECT command_id FROM orchestration_command_receipts WHERE command_type IN ('thread.settle','thread.auto-settle','thread.runtime-mode.set','thread.model-selection.set','provider.switch','provider-session.detach','thread.delete','thread.metadata.update','thread.workspace.move','thread.tool-overrides.set'))`

const queuedStartEffect = `c.effect_type='provider-turn.start' AND (c.command_id=('command:system:start-queued:'||json_extract(c.payload_json,'$.runId')) OR EXISTS (SELECT 1 FROM orchestration_command_receipts r WHERE r.command_id=c.command_id AND r.command_type='thread.metadata.update'))`

const ownedInterrupt = `c.effect_type='provider-turn.interrupt' AND c.command_id IN (SELECT command_id FROM orchestration_command_receipts WHERE command_type IN ('thread.stop','run.interrupt','subagent.stop','queued-message.promote-to-steer'))`

// An asynchronous answer can steer an active turn under its original response command.
const ownedSteer = `c.effect_type='provider-turn.steer' AND c.command_id IN (SELECT command_id FROM orchestration_command_receipts WHERE command_type IN ('queued-message.promote-to-steer','message.dispatch','runtime-request.respond'))`

func (s *Server) drainLocalEffects() {
	if err := s.recoverMissingRemoteStops(); err != nil && s.ctx.Err() == nil {
		fmt.Fprintln(os.Stderr, "recover remote task stops:", err)
	}
	for s.ctx.Err() == nil {
		delay, err := s.completeLocalEffects()
		if err != nil && s.ctx.Err() == nil {
			fmt.Fprintln(os.Stderr, "local effect:", err)
		}
		select {
		case <-s.ctx.Done():
			return
		case <-s.effectWake:
		case <-time.After(delay):
		}
	}
}

func (s *Server) completeLocalEffects() (time.Duration, error) {
	// Persist completion after delivery so process loss can replay a claimed effect.
	owner := fmt.Sprintf("orchestration-v2:%d", os.Getpid())
	for s.ctx.Err() == nil {
		ts := now()
		var id string
		eligibleKinds := "(" + settleDetachRow + ") OR (c.effect_type='provider-session.detach' AND json_extract(c.payload_json,'$.revokeMcpCredential')=1) OR (" + queuedStartEffect + ") OR c.effect_type IN ('provider-session.apply-thread-title','attachment.cleanup','delegated-tasks.stop','thread-content.purge','terminal.cleanup','preview.cleanup','scheduled-tasks.cleanup') OR (" + ownedInterrupt + ") OR (" + ownedSteer + ") OR (c.effect_type='provider-turn.restart' AND c.command_id IN (SELECT command_id FROM orchestration_command_receipts WHERE command_type IN ('queued-message.promote-to-steer','message.dispatch')))"
		if len(s.titleSlots) < cap(s.titleSlots) {
			eligibleKinds += " OR c.effect_type='thread-title.generate'"
		}
		if len(s.captureSlots) < cap(s.captureSlots) {
			eligibleKinds += " OR c.effect_type='checkpoint.capture' OR c.effect_type='provider-thread.rollback'"
		}
		eligible := ` FROM orchestration_v2_effect_outbox c WHERE (` + eligibleKinds + `) AND c.status='pending'
		AND NOT EXISTS (SELECT 1 FROM orchestration_v2_effect_outbox prior WHERE prior.thread_id=c.thread_id AND prior.effect_type!='thread-title.generate' AND
		(prior.status='running' OR (prior.status='pending' AND prior.rowid<c.rowid)))`
		const order = " ORDER BY c.available_at,c.created_at,c.effect_id LIMIT 1"
		ready := "SELECT c.effect_id" + eligible + " AND c.available_at<=?" + order
		// An idle poll must not take the command writer while another process holds a lock.
		var due string
		err := s.exportReaders.QueryRowContext(s.ctx, "SELECT c.available_at"+eligible+order).Scan(&due)
		if errors.Is(err, sql.ErrNoRows) {
			return time.Second, nil
		}
		if err != nil {
			return time.Second, err
		}
		if deadline, err := time.Parse(time.RFC3339Nano, due); err == nil && due > ts {
			return min(time.Second, max(0, time.Until(deadline))), nil
		}
		var thread, kind, payload, command string
		var attempt int
		err = s.db.QueryRowContext(s.ctx, `UPDATE orchestration_v2_effect_outbox SET status='running',attempt_count=attempt_count+1,lease_owner=?,updated_at=?,last_error=NULL
		WHERE effect_id=(`+ready+`) RETURNING effect_id,thread_id,effect_type,payload_json,attempt_count,command_id`, owner, ts, ts).Scan(&id, &thread, &kind, &payload, &attempt, &command)
		if errors.Is(err, sql.ErrNoRows) {
			return time.Second, nil
		}
		if err != nil {
			return time.Second, err
		}
		if kind == "thread-title.generate" {
			s.titleSlots <- struct{}{}
			s.jobs.Go(func() {
				defer func() { <-s.titleSlots; s.wakeEffects() }()
				problem := s.generateConversationTitle(thread, command, payload)
				if s.ctx.Err() == nil {
					if err := s.finishLocalEffect(id, owner, thread, attempt, problem); err != nil && s.ctx.Err() == nil {
						fmt.Fprintln(os.Stderr, "finish thread title:", err)
					}
				}
			})
			continue
		}
		if kind == "provider-thread.rollback" {
			s.captureSlots <- struct{}{}
			s.jobs.Go(func() {
				defer func() { <-s.captureSlots; s.wakeEffects() }()
				var req object
				err := json.Unmarshal([]byte(payload), &req)
				if err == nil {
					err = s.rewindConversation(thread, command, req)
				}
				if err != nil && attempt >= 5 && s.ctx.Err() == nil {
					message := failedRollbackMessage
					if strings.Contains(err.Error(), "index.lock") && strings.Contains(err.Error(), "File exists") {
						message = gitIndexLocked
					}
					if _, failErr := s.changeThreadSidebar(object{"type": "checkpoint.rollback.fail", "commandId": command + ":rollback-failed", "requestId": command, "threadId": thread, "message": message}); failErr != nil {
						fmt.Fprintln(os.Stderr, "record rollback failure:", failErr)
					}
				}
				if finishErr := s.finishLocalEffect(id, owner, thread, attempt, err); finishErr != nil && s.ctx.Err() == nil {
					fmt.Fprintln(os.Stderr, "finish rollback:", finishErr)
				}
			})
			continue
		}
		if kind == "checkpoint.capture" {
			s.captureSlots <- struct{}{}
			s.jobs.Go(func() {
				defer func() { <-s.captureSlots; s.wakeEffects() }()
				var request object
				problem := json.Unmarshal([]byte(payload), &request)
				if problem == nil {
					problem = s.captureRun(thread, request)
				}
				if finishErr := s.finishLocalEffect(id, owner, thread, attempt, problem); finishErr != nil {
					if s.ctx.Err() == nil {
						fmt.Fprintln(os.Stderr, "finish checkpoint:", finishErr)
					}
					return
				}
				if problem == nil || attempt >= 5 {
					lock := s.lockQueue(thread)
					defer lock.Unlock()
					if err := s.advanceAfterRun(thread, queueStart{ended: rawString(request, "runId")}); err != nil && s.ctx.Err() == nil {
						fmt.Fprintln(os.Stderr, "deliver after checkpoint:", err)
					}
				}
			})
			continue
		}
		if kind == "provider-turn.start" {
			var req object
			if err = json.Unmarshal([]byte(payload), &req); err == nil {
				var launched bool
				launched, err = s.startQueuedEffect(id, thread, rawString(req, "runId"))
				if launched {
					// The provider acknowledgment settles this effect.
					continue
				}
			}
		}
		if kind == "provider-turn.restart" {
			var req object
			if err = json.Unmarshal([]byte(payload), &req); err == nil {
				err = s.interruptRestart(thread, id, owner, attempt, req)
				if err == nil {
					// The replacement turn acknowledges the effect after it starts.
					continue
				}
			}
		}
		if kind == "provider-turn.steer" {
			var req object
			if err = json.Unmarshal([]byte(payload), &req); err == nil {
				err = s.executeSteerEffect(id, thread, req)
			}
		}
		if kind == "provider-turn.interrupt" {
			var request object
			if err = json.Unmarshal([]byte(payload), &request); err == nil {
				if request["subagent"] != nil {
					err = s.deliverSubagentStop(thread, request)
				} else {
					err = s.deliverInterrupt(thread, rawString(request, "providerTurnId"))
					if err == nil {
						continue
					} // The turn finalizer owns this effect.
				}
			}
		}
		if kind == "provider-session.apply-model-selection" || kind == "provider-session.detach" || kind == applyThreadTitle {
			var request object
			if err = json.Unmarshal([]byte(payload), &request); err == nil {
				err = s.deliverSessionChange(thread, request)
			}
		}
		if kind == "delegated-tasks.stop" {
			var request object
			if err = json.Unmarshal([]byte(payload), &request); err == nil {
				err = s.stopDelegatedTree(thread, command, request["reason"], map[string]bool{})
			}
		}
		if kind == "scheduled-tasks.cleanup" || kind == "terminal.cleanup" || kind == "thread-content.purge" {
			err = s.cleanDeletedThread(thread, kind)
		}
		if kind == "attachment.cleanup" {
			var request object
			err = json.Unmarshal([]byte(payload), &request)
			if err == nil {
				err = s.cleanupEffectAttachments(thread, request)
			}
		}
		if err = s.finishLocalEffect(id, owner, thread, attempt, err); err != nil {
			return time.Second, err
		}
	}
	return time.Second, nil
}

func (s *Server) finishLocalEffect(id, owner, thread string, attempt int, cause error) error {
	ts := now()
	var err error
	switch {
	case cause == nil:
		_, err = s.db.ExecContext(s.ctx, "UPDATE orchestration_v2_effect_outbox SET status='succeeded',lease_owner=NULL,completed_at=?,updated_at=?,last_error=NULL WHERE effect_id=? AND status='running' AND lease_owner=?", ts, ts, id, owner)
	case attempt >= 5:
		_, err = s.db.ExecContext(s.ctx, "UPDATE orchestration_v2_effect_outbox SET status='failed',lease_owner=NULL,completed_at=?,updated_at=?,last_error=? WHERE effect_id=? AND lease_owner=?", ts, ts, cause.Error(), id, owner)
	default:
		delay := 100 * time.Millisecond << max(0, attempt-1)
		_, err = s.db.ExecContext(s.ctx, "UPDATE orchestration_v2_effect_outbox SET status='pending',lease_owner=NULL,available_at=?,updated_at=?,last_error=? WHERE effect_id=? AND lease_owner=?", iso(time.Now().Add(delay)), ts, cause.Error(), id, owner)
	}
	if err == nil && cause == nil {
		s.retryDeletedWorktreeRetention(thread)
	}
	return err
}

func (s *Server) afterSettlement(thread string) {
	var settled bool
	if err := s.db.QueryRow("SELECT deleted_at IS NULL AND json_extract(payload_json,'$.settledOverride')='settled' FROM orchestration_v2_projection_threads WHERE thread_id=?", thread).Scan(&settled); err != nil || !settled {
		return
	}
	s.terminals.closeOnSettle(thread)
	if err := s.startSettlementScript(thread); err != nil {
		fmt.Fprintln(os.Stderr, "settlement script:", err)
	}
}

func (s *Server) deliverInterrupt(thread, providerTurn string) error {
	var run, status string
	err := s.exportReaders.QueryRowContext(s.ctx, `SELECT a.run_id,p.status FROM orchestration_v2_projection_provider_turns p JOIN orchestration_v2_projection_run_attempts a ON a.attempt_id=p.run_attempt_id WHERE p.thread_id=? AND p.provider_turn_id=?`, thread, providerTurn).Scan(&run, &status)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if status == "running" && s.interruptTurn(thread, run, false) {
		return nil
	}
	tx, err := s.db.BeginTx(s.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ctrl := &runControl{}
	if err = s.finishInterrupt(tx, thread, providerTurn, false, ctrl); err != nil {
		return err
	}
	if err = tx.Commit(); err == nil {
		s.signalStream("thread/"+thread, false)
		s.signalStream("shell", false)
		ctrl.notifyChildren(s)
	}
	return err
}

func (s *Server) wakeEffects() {
	select {
	case s.effectWake <- struct{}{}:
	default:
	}
}
