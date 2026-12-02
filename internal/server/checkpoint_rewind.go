package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"t3go/internal/codex"
)

type conversationRewind struct {
	thread      object
	point       rewindPoint
	runs, stale []object
	count       int
}

func (s *Server) loadRewind(thread string, req object) (*conversationRewind, error) {
	tx, err := s.exportReaders.BeginTx(s.ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	t, err := rollbackRow(tx, "OrchestrationV2AppThreadJson", "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id=?", thread)
	if err != nil {
		return nil, err
	}
	if t == nil {
		return nil, errors.New("thread is missing")
	}
	if t["deletedAt"] != nil {
		return nil, nil
	}
	point, detail, err := readRewindPoint(tx, t, req)
	if err != nil {
		return nil, err
	}
	if detail != "" {
		return nil, errors.New(detail)
	}
	if point.provider["id"] != req["providerThreadId"] || point.provider["providerInstanceId"] != asObject(t["modelSelection"])["instanceId"] {
		return nil, fmt.Errorf("Active provider changed before rollback target %s could execute on thread %s.", req["checkpointId"], thread)
	}
	r := &conversationRewind{thread: t, point: point}
	r.runs, err = storedObjects(tx, "OrchestrationV2RunJson", `SELECT payload_json FROM orchestration_v2_projection_runs WHERE thread_id=? AND ordinal>? AND status IN ('completed','interrupted','failed','cancelled') ORDER BY ordinal`, thread, point.ordinal)
	if err != nil {
		return nil, err
	}
	r.stale, err = storedObjects(tx, "OrchestrationV2CheckpointJson", `SELECT payload_json FROM orchestration_v2_projection_checkpoints WHERE thread_id=?1 AND status='ready' AND ((scope_id=?2 AND app_run_ordinal>?3) OR (ordinal_within_scope>?3 AND scope_id IN (SELECT scope_id FROM orchestration_v2_projection_checkpoint_scopes WHERE thread_id=?1 AND kind='manual'))) ORDER BY scope_id=?2 DESC,scope_id,ordinal_within_scope`, thread, req["scopeId"], point.ordinal)
	if err != nil {
		return nil, err
	}
	err = tx.QueryRow(`SELECT count(*) FROM orchestration_v2_projection_provider_turns p WHERE thread_id=?1 AND provider_thread_id=?2 AND status IN ('completed','failed','interrupted','cancelled') AND json_extract(payload_json,'$.nativeTurnRef') IS NOT NULL AND (?3 IS NULL OR ordinal>?3) AND NOT EXISTS (SELECT 1 FROM orchestration_v2_projection_run_attempts a JOIN orchestration_v2_projection_runs r USING(run_id) WHERE a.attempt_id=p.run_attempt_id AND a.thread_id=?1 AND r.thread_id=?1 AND r.status='rolled_back')`, thread, req["providerThreadId"], point.turn["ordinal"]).Scan(&r.count)
	if err != nil {
		return nil, err
	}
	return r, tx.Commit()
}

func revertNativeTurns(client *codex.Client, native string, count int) (string, error) {
	var cursor any
	seen := map[string]bool{}
	before := ""
	for count > 0 {
		page, err := client.Call("thread/turns/list", object{"threadId": native, "cursor": cursor, "limit": min(count, 100), "sortDirection": "desc", "itemsView": "summary"})
		if err != nil {
			return "", err
		}
		turns, ok := page["data"].([]any)
		if !ok {
			return "", errors.New("invalid Codex turns page")
		}
		for _, v := range turns {
			before = rawString(asObject(v), "id")
			if before == "" {
				return "", errors.New("missing Codex turn id")
			}
			count--
			if count == 0 {
				break
			}
		}
		if count == 0 {
			break
		}
		next, ok := page["nextCursor"].(string)
		if !ok {
			break
		}
		if seen[next] {
			return "", errors.New("Thread history pagination repeated a cursor.")
		}
		seen[next] = true
		cursor = next
	}
	method, args := "thread/read", object{"threadId": native, "includeTurns": false}
	if before != "" {
		method, args = "thread/revert", object{"threadId": native, "beforeTurnId": before}
	}
	result, err := client.Call(method, args)
	if err != nil {
		return "", err
	}
	id := rawString(asObject(result["thread"]), "id")
	if id == "" {
		return "", errors.New("Codex returned an empty thread id")
	}
	return id, nil
}

func (r *conversationRewind) revert(s *Server) error {
	if len(r.runs) == 0 {
		return nil
	}
	p := r.point.provider
	if p["driver"] == "claudeAgent" {
		return r.rewindClaude(s)
	}
	if p["driver"] != "codex" {
		return fmt.Errorf("unsupported rollback driver %v", p["driver"])
	}
	if r.count > 0 {
		ctx, cancel := context.WithTimeout(s.ctx, 2*time.Minute)
		defer cancel()
		native := rawString(asObject(p["nativeThreadRef"]), "nativeId")
		if native == "" {
			return errors.New("missing Codex thread id")
		}
		client, err := s.openCodex(ctx, rawString(p, "providerInstanceId"))
		if err != nil {
			return err
		}
		defer client.Close()
		read, err := client.Call("thread/read", object{"threadId": native, "includeTurns": false})
		if err != nil {
			return err
		}
		history := asObject(read["thread"])
		if history["historyMode"] != "paginated" {
			return errors.New("Codex thread does not use paginated history")
		}
		if asObject(history["status"])["type"] == "notLoaded" {
			if _, err = client.Call("thread/resume", object{"threadId": native, "excludeTurns": true}); err != nil {
				return err
			}
		}
		id, err := revertNativeTurns(client, native, r.count)
		if err != nil {
			return err
		}
		p["nativeThreadRef"] = object{"driver": "codex", "nativeId": id, "strength": "strong"}
	}
	p["nativeConversationHeadRef"], p["status"] = r.point.turn["nativeTurnRef"], "idle"
	return nil
}

func (s *Server) discardRewindRefs(r *conversationRewind) error {
	scopes := s.captureScopes(r.point.scope, rawString(r.thread, "projectId"), rawString(r.thread, "worktreePath"), false)
	for i, scope := range scopes {
		id, cwd := rawString(scope.record, "id"), rawString(scope.record, "cwd")
		var refs []string
		if i == 0 {
			for _, cp := range r.stale {
				if cp["scopeId"] == id {
					refs = append(refs, rawString(cp, "ref"))
				}
			}
		} else {
			for _, run := range r.runs {
				refs = append(refs, checkpointRef(id, int(queueNumber(run, "ordinal"))))
			}
		}
		if len(refs) == 0 {
			continue
		}
		var err error
		s.captureLocks.with(s.ctx, realOrClean(cwd), func() {
			if i > 0 {
				s.checkpointStates.Delete(id)
			}
			var input strings.Builder
			for _, ref := range refs {
				if !strings.HasPrefix(ref, "refs/t3/orchestration-v2/checkpoints/") || strings.ContainsAny(ref, " \n\r\t\x00") {
					err = errors.New("invalid checkpoint ref")
					return
				}
				input.WriteString("delete " + ref + "\n")
			}
			_, err = checkpointGit(s.ctx, cwd, gitOptions{stdin: input.String()}, "update-ref", "--stdin")
		})
		if err != nil && i == 0 {
			return err
		}
	}
	return s.ctx.Err()
}

func (s *Server) applyRewind(r *conversationRewind, request string, left []string) error {
	tx, err := s.db.BeginTx(s.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ts, thread := now(), rawString(r.thread, "id")
	if err = addUnrestored(tx, thread, request, ts, left); err != nil {
		return err
	}
	write := func(kind string, p, meta object) error {
		return storeSystemThreadChange(tx, thread, threadChange{kind, ts, p, meta, nil})
	}
	p := r.point.provider
	p["updatedAt"], p["lastRunOrdinal"] = ts, nil
	if r.point.ordinal > 0 {
		p["lastRunOrdinal"] = r.point.ordinal
	}
	if err = write("provider-thread.updated", p, changeMeta(nil, nil, p["providerInstanceId"], p["driver"])); err != nil {
		return err
	}
	if p["id"] != r.thread["activeProviderThreadId"] {
		if _, err = tx.Exec(`UPDATE orchestration_v2_projection_threads SET active_provider_thread_id=?1,updated_at=?2,payload_json=json_set(payload_json,'$.activeProviderThreadId',?1,'$.updatedAt',?2) WHERE thread_id=?3`, p["id"], ts, thread); err != nil {
			return err
		}
	}
	for _, cp := range r.stale {
		cp["status"] = "stale"
		if err = write("checkpoint.captured", cp, changeMeta(cp["runId"], cp["nodeId"], p["providerInstanceId"], nil)); err != nil {
			return err
		}
	}
	for _, run := range r.runs {
		node, err := rollbackRow(tx, "OrchestrationV2ExecutionNodeJson", "SELECT payload_json FROM orchestration_v2_projection_nodes WHERE node_id=? AND thread_id=?", run["rootNodeId"], thread)
		if err != nil {
			return err
		}
		meta := changeMeta(run["id"], node["id"], run["providerInstanceId"], nil)
		run["status"], run["completedAt"] = "rolled_back", ts
		if err = write("run.updated", run, meta); err != nil {
			return err
		}
		if node != nil {
			node["status"], node["completedAt"] = "rolled_back", ts
			if err = write("node.updated", node, meta); err != nil {
				return err
			}
		}
	}
	if err = tx.Commit(); err == nil {
		s.signalStream("thread/"+thread, false)
		s.signalStream("shell", false)
	}
	return err
}

func (s *Server) rewindConversation(thread, request string, req object) error {
	r, err := s.loadRewind(thread, req)
	if err != nil || r == nil {
		return err
	}
	var targets []restoreFolder
	var left []string
	if req["restoreFiles"] != false {
		release, err := s.reservations.acquire(s.ctx, rawString(r.thread, "worktreePath"), true)
		if err != nil {
			return err
		}
		defer release()
		r, err = s.loadRewind(thread, req)
		if err != nil || r == nil {
			return err
		}
	}
	if work := rawString(r.thread, "worktreePath"); work != "" {
		release, err := s.worktreeLeases.acquire(s.ctx, reservationPath(work))
		if err != nil {
			return err
		}
		defer release()
	}
	if err = s.prepareRewindWorktree(r); err != nil {
		return err
	}
	if req["restoreFiles"] != false {
		targets, left, err = s.restoreFolders(r)
		if err != nil {
			return err
		}
	}
	if err = r.revert(s); err != nil {
		return err
	}
	if len(targets) > 0 {
		if err = s.restoreRewind(s.ctx, targets); err != nil {
			return err
		}
	}
	if err = s.discardRewindRefs(r); err != nil {
		return err
	}
	lock := s.lockQueue(thread)
	defer lock.Unlock()
	return s.applyRewind(r, request, left)
}
