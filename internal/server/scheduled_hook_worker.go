package server

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

type hookJob struct {
	id, created, prompt string
	persisted           bool
}

func (s *Server) hookSkipped(task object, j *hookJob) string {
	switch {
	case task["createdAt"] != j.created:
		return "The task was replaced before this delivery ran."
	case asObject(task["schedule"])["type"] != "webhook":
		return "The task's trigger changed before this delivery ran."
	case task["blockedByPolicy"] != nil:
		return rawString(task, "blockedByPolicy")
	case task["enabled"] != true:
		return "The task was paused before this delivery ran."
	}
	return ""
}

func (s *Server) markScheduleStarted(ctx context.Context, id, at string, job *hookJob) error {
	var delivery any
	if job != nil {
		delivery = job.id
	}
	const update = `UPDATE scheduled_tasks SET updated_at=?,last_run_at=?,last_run_status='running',last_run_error=NULL,last_run_webhook_delivery_id=? WHERE task_id=? RETURNING task_id`
	var marked string
	var err error
	if job != nil && job.persisted {
		var tx *sql.Tx
		tx, err = s.db.BeginTx(ctx, nil)
		if err == nil {
			defer tx.Rollback()
			err = tx.QueryRowContext(ctx, update, at, at, delivery, id).Scan(&marked)
			if err == nil {
				_, err = tx.Exec("UPDATE scheduled_task_webhook_pending SET state='running' WHERE delivery_id=?", job.id)
			}
			if err == nil {
				err = tx.Commit()
			}
		}
	} else {
		err = s.db.QueryRowContext(ctx, update, at, at, delivery, id).Scan(&marked)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return scheduledTaskError(id, "Schedule task not found.", nil)
	}
	if err != nil {
		return scheduledTaskError(id, "Could not mark schedule task as running.", sqliteFailure(err))
	}
	return nil
}

// The admission mutex covers both the queue and its worker's lifetime.
func (s *Server) startHookWorker(id string, w *hookWindow) {
	if w.working {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return
	}
	w.working = true
	s.jobs.Go(func() { s.drainHookJobs(id, w) })
}

func (s *Server) drainHookJobs(id string, w *hookWindow) {
	for {
		s.hooks.mu.Lock()
		if s.ctx.Err() != nil || len(w.queue) == 0 {
			w.working = false
			s.hooks.mu.Unlock()
			return
		}
		job := w.queue[0]
		w.queue[0] = hookJob{}
		w.queue = w.queue[1:]
		s.hooks.mu.Unlock()
		if job.persisted {
			if err := s.drainPersistedHooks(id); err != nil && s.ctx.Err() == nil {
				fmt.Fprintln(os.Stderr, "run pending webhook delivery:", err)
			}
		} else {
			if err := s.executeHook(id, job); err != nil && s.ctx.Err() == nil {
				fmt.Fprintln(os.Stderr, "run webhook delivery:", err)
			}
			s.hooks.mu.Lock()
			w.immediate--
			s.hooks.mu.Unlock()
		}
	}
}

func (s *Server) pollHookWindows(ctx context.Context, at time.Time) error {
	ms := at.UnixMilli()
	ids, err := queryIDs(ctx, s.exportReaders, `SELECT DISTINCT task_id FROM scheduled_task_webhook_pending WHERE state!='pending' OR due_at<=?`, ms)
	if err != nil || len(ids) == 0 {
		return err
	}
	if _, err = s.db.ExecContext(ctx, "UPDATE scheduled_task_webhook_pending SET state='dispatching' WHERE state='pending' AND due_at<=?", ms); err != nil {
		return err
	}
	for _, id := range ids {
		task, err := s.scheduledTask(ctx, id)
		if err != nil {
			return err
		}
		s.hooks.mu.Lock()
		w := s.hookWindow(task)
		pending := false
		for _, j := range w.queue {
			if j.persisted {
				pending = true
				break
			}
		}
		if !pending {
			w.queue = append(w.queue, hookJob{persisted: true})
		}
		s.startHookWorker(id, w)
		s.hooks.mu.Unlock()
	}
	return nil
}

func (s *Server) drainPersistedHooks(id string) error {
	for s.ctx.Err() == nil {
		var j hookJob
		var raw, payload []byte
		var state string
		err := s.exportReaders.QueryRowContext(s.ctx, `SELECT delivery_id,task_json,request_json,state FROM scheduled_task_webhook_pending WHERE task_id=? AND state IN ('dispatching','running','completed','failed') ORDER BY due_at,rowid LIMIT 1`, id).Scan(&j.id, &raw, &payload, &state)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		j.persisted = true
		var failure string
		switch state {
		case "failed":
			failure = "The run failed to start."
		case "completed":
		default:
			var req hookExpressions
			var snapshot object
			if json.Unmarshal(raw, &snapshot) != nil || json.Unmarshal(payload, &req.hookPayload) != nil || rawString(snapshot, "createdAt") == "" {
				failure = "The pending webhook payload could not be prepared."
				break
			}
			j.created = rawString(snapshot, "createdAt")
			if state == "dispatching" {
				t, err := s.scheduledTask(s.ctx, id)
				if err != nil {
					return err
				}
				if t["createdAt"] == j.created && t["prompt"] != snapshot["prompt"] {
					snapshot["prompt"] = t["prompt"]
					if _, err = s.db.ExecContext(s.ctx, "UPDATE scheduled_task_webhook_pending SET task_json=? WHERE delivery_id=?", jsJSON(snapshot), j.id); err != nil {
						return err
					}
				}
			}
			var missing []string
			j.prompt, missing = req.render(rawString(snapshot, "prompt"), hex.EncodeToString(peerRandom(6)))
			if _, err = s.db.ExecContext(s.ctx, "UPDATE scheduled_task_webhook_deliveries SET rendered_prompt=?,missing_fields_json=? WHERE delivery_id=?", utf16Prefix(j.prompt, 65536), jsJSON(missing), j.id); err != nil {
				return err
			}
			if jsLength(strings.Trim(j.prompt, jsWhitespace)) > 120000 {
				failure = hookTooLong
				break
			}
			if err := s.executeHook(id, j); err != nil {
				return err
			}
			continue
		}
		if err := s.settleHook(j, failure); err != nil {
			return err
		}
	}
	return s.ctx.Err()
}

func (s *Server) executeHook(id string, j hookJob) error {
	result, err := s.runScheduled(s.ctx, id, "webhook", &j)
	if s.ctx.Err() != nil {
		return s.ctx.Err()
	}
	failure := ""
	if err != nil {
		failure = err.Error()
		switch failure {
		case "The task was paused before this delivery ran.", "The task was replaced before this delivery ran.", "The task's trigger changed before this delivery ran.":
		case "Schedule task not found.":
			failure = "The task was deleted before this delivery ran."
		default:
			failure = "The run failed to start."
		}
	} else if result["dispatchFailed"] == true {
		failure = "The run failed to start."
	}
	return s.settleHook(j, failure)
}

func (s *Server) settleHook(j hookJob, failure string) error {
	if failure == "" && !j.persisted {
		return nil
	}
	tx, err := s.db.BeginTx(s.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if failure != "" {
		if _, err = tx.Exec("UPDATE scheduled_task_webhook_deliveries SET outcome='dispatch_failed',error=? WHERE delivery_id=?", failure, j.id); err != nil {
			return err
		}
		if _, err = tx.Exec("DELETE FROM scheduled_task_webhook_replay_keys WHERE delivery_id=?", j.id); err != nil {
			return err
		}
		if _, err = tx.Exec(`DELETE FROM scheduled_task_webhook_relay_deliveries WHERE relay_delivery_id IN (SELECT substr(value,16) FROM scheduled_task_webhook_pending,json_each(delivery_ids_json) WHERE delivery_id=? AND value LIKE 'delivery:relay:%')`, j.id); err != nil {
			return err
		}
		if relay, ok := strings.CutPrefix(j.id, "delivery:relay:"); ok {
			if _, err = tx.Exec("DELETE FROM scheduled_task_webhook_relay_deliveries WHERE relay_delivery_id=?", relay); err != nil {
				return err
			}
		}
	}
	if j.persisted {
		if _, err = tx.Exec("DELETE FROM scheduled_task_webhook_pending WHERE delivery_id=?", j.id); err != nil {
			return err
		}
	}
	return tx.Commit()
}
