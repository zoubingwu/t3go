package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"time"
)

type checkpointTarget struct {
	thread                     string
	run, node, scope, provider object
	ordinal                    int
	sideChat                   bool
	preserved                  map[int]bool
	project, worktree          string
	recorded                   map[string]object
	baselines                  map[string]bool
}

func readCheckpointTarget(ctx context.Context, tx *sql.Tx, thread, run, scope string) (*checkpointTarget, error) {
	var r, n, p, sc []byte
	t := &checkpointTarget{thread: thread, preserved: map[int]bool{}, recorded: map[string]object{}, baselines: map[string]bool{}}
	err := tx.QueryRowContext(ctx, `SELECT r.payload_json,n.payload_json,p.payload_json,s.payload_json,r.ordinal,coalesce(json_extract(t.payload_json,'$.lineage.sideChat'),0),coalesce(json_extract(t.payload_json,'$.projectId'),''),coalesce(json_extract(t.payload_json,'$.worktreePath'),'')
	FROM orchestration_v2_projection_runs r JOIN orchestration_v2_projection_threads t ON t.thread_id=r.thread_id
	LEFT JOIN orchestration_v2_projection_nodes n ON n.thread_id=r.thread_id AND n.node_id=json_extract(r.payload_json,'$.rootNodeId')
	LEFT JOIN orchestration_v2_projection_provider_threads p ON p.provider_thread_id=json_extract(r.payload_json,'$.providerThreadId') AND p.provider_thread_id IN (SELECT provider_thread_id FROM orchestration_v2_projection_provider_threads WHERE `+taskProviderFilter+`)
	LEFT JOIN orchestration_v2_projection_checkpoint_scopes s ON s.thread_id=r.thread_id AND s.scope_id=?2
	WHERE r.thread_id=?1 AND r.run_id=?3`, thread, scope, run).Scan(&r, &n, &p, &sc, &t.ordinal, &t.sideChat, &t.project, &t.worktree)
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(r, &t.run); err != nil {
		return nil, err
	}
	if t.run["status"] == "rolled_back" || t.run["checkpointId"] != nil && settledCapture(t.run) {
		return nil, nil
	}
	if !settledCapture(t.run) && t.run["status"] != "waiting" || len(n) == 0 || len(sc) == 0 || len(p) == 0 {
		return nil, errors.New("The persisted checkpoint capture target is incomplete or was discarded.")
	}
	for _, v := range []struct {
		raw    []byte
		target *object
	}{{n, &t.node}, {sc, &t.scope}, {p, &t.provider}} {
		if err = json.Unmarshal(v.raw, v.target); err != nil {
			return nil, err
		}
	}
	if t.node["checkpointScopeId"] != scope {
		return nil, errors.New("The persisted checkpoint capture target is incomplete or was discarded.")
	}
	rows, err := tx.QueryContext(ctx, `SELECT ordinal_within_scope FROM orchestration_v2_projection_checkpoints WHERE thread_id=? AND scope_id=? AND (status='ready' OR (status IN ('missing','error') AND run_id IS NOT NULL))`, thread, scope)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var n int
		if err = rows.Scan(&n); err != nil {
			return nil, err
		}
		t.preserved[n] = true
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	manual, err := tx.QueryContext(ctx, `SELECT s.scope_id,s.payload_json,EXISTS(SELECT 1 FROM orchestration_v2_projection_checkpoints c WHERE c.scope_id=s.scope_id AND c.thread_id=s.thread_id AND c.ordinal_within_scope=? AND (c.status='ready' OR (c.status IN ('missing','error') AND c.run_id IS NOT NULL))) FROM orchestration_v2_projection_checkpoint_scopes s WHERE s.thread_id=? AND s.kind='manual'`, max(0, t.ordinal-1), thread)
	if err != nil {
		return nil, err
	}
	defer manual.Close()
	for manual.Next() {
		var id string
		var raw []byte
		var baseline bool
		var p object
		if err = manual.Scan(&id, &raw, &baseline); err != nil {
			return nil, err
		}
		if err = json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		t.recorded[id], t.baselines[id] = p, baseline
	}
	return t, manual.Err()
}

func settledCapture(run object) bool {
	return run["status"] == "completed" || run["status"] == "interrupted" || run["status"] == "cancelled"
}

func (s *Server) prepareCheckpoint(ctx context.Context, t *turn) {
	if t.prepared == nil || asObject(t.thread["lineage"])["sideChat"] == true {
		return
	}
	scope := rawString(t.prepared.node, "checkpointScopeId")
	n, err := strconv.Atoi(fmt.Sprint(t.run["ordinal"]))
	if err != nil || scope == "" {
		return
	}
	scopes := s.captureScopes(rootCheckpointScope(t.prepared.node, t.cwd, t.run["requestedAt"]), rawString(t.thread, "projectId"), rawString(t.thread, "worktreePath"), false)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ordinal := max(0, n-1)
	s.eachCaptureScope(ctx, scopes, func(i int, scope captureScope) {
		cwd, id := rawString(scope.record, "cwd"), rawString(scope.record, "id")
		if ctx.Err() != nil {
			return
		}
		head := ""
		if i != 0 {
			state, ok := s.checkpointStates.Load(id)
			if ok && state.(repositoryBaseline).ordinal == ordinal {
				return
			}
			head = cleanCheckpointHead(ctx, cwd)
		}
		if head == "" {
			ref := checkpointRef(id, ordinal)
			if checkpointRepository(ctx, cwd) != "ready" {
				return
			}
			if checkpointRefStatus(ctx, cwd, ref) == "missing" {
				if err := captureCheckpointRef(ctx, cwd, ref, "", scope.exclude); err != nil {
					return
				}
			}
		}
		if i != 0 {
			s.checkpointStates.Store(id, repositoryBaseline{ordinal, head, time.Now().Unix()})
		}
	})
}

func (t *checkpointTarget) snapshot(ctx context.Context, ts string, sc captureScope, cleanHead string) ([]threadChange, object, bool) {
	scope, cwd := rawString(sc.record, "id"), rawString(sc.record, "cwd")
	meta := func(run any) object {
		return changeMeta(run, t.node["id"], t.run["providerInstanceId"], t.provider["driver"])
	}
	repo := "missing"
	if !t.sideChat {
		repo = checkpointRepository(ctx, cwd)
	}
	makeRecord := func(n int) object {
		return object{"id": checkpointID(scope, n), "scopeId": scope, "threadId": t.thread, "runId": nil, "nodeId": t.node["id"], "ordinalWithinScope": n, "appRunOrdinal": nil, "parentCheckpointId": nil, "ref": checkpointRef(scope, n), "status": repo, "files": []any{}, "capturedAt": t.run["requestedAt"]}
	}
	var changes []threadChange
	previous := max(0, t.ordinal-1)
	ordinals := slices.Compact([]int{0, previous})
	manual := sc.record["kind"] == "manual"
	if manual {
		ordinals = []int{previous}
	}
	for _, n := range ordinals {
		if !manual && t.preserved[n] || manual && t.baselines[scope] {
			continue
		}
		base := makeRecord(n)
		if repo == "ready" {
			base["status"] = checkpointRefStatus(ctx, cwd, rawString(base, "ref"))
		}
		changes = append(changes, threadChange{"checkpoint.captured", ts, base, meta(nil), nil})
	}
	p := makeRecord(t.ordinal)
	ref := rawString(p, "ref")
	p["runId"], p["appRunOrdinal"], p["parentCheckpointId"], p["capturedAt"] = t.run["id"], t.ordinal, checkpointID(scope, previous), ts
	if manual {
		p["appRunOrdinal"] = nil
	}
	var summaryErr error
	if repo == "ready" {
		var err error
		if cleanHead == "" {
			err = captureCheckpointRef(ctx, cwd, ref, checkpointRef(scope, previous), sc.exclude)
		} else {
			err = captureHeadRef(ctx, cwd, ref, cleanHead, 0)
		}
		if err != nil {
			p["status"] = "error"
			if errors.Is(err, errIgnoredCheckpoint) {
				p["status"] = "missing"
			}
		} else if previousRef := checkpointRef(scope, previous); checkpointRefStatus(ctx, cwd, previousRef) == "ready" {
			p["files"], summaryErr = checkpointFileStats(ctx, cwd, previousRef, ref, sc.exclude)
		}
	}
	return append(changes, threadChange{"checkpoint.captured", ts, p, meta(t.run["id"]), nil}), p, summaryErr != nil
}

func (t *checkpointTarget) finish(tx *sql.Tx, changes []threadChange, p object, ts string) error {
	c := sidebarCommand{id: "command:effect:checkpoint.capture:" + rawString(t.run, "id"), thread: t.thread, op: "checkpoint.capture"}
	if replay, err := c.replay(tx); err != nil || replay != nil {
		return err
	}
	var raw []byte
	err := tx.QueryRow("SELECT payload_json FROM orchestration_v2_projection_runs WHERE thread_id=? AND run_id=?", t.thread, t.run["id"]).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var run object
	if err = json.Unmarshal(raw, &run); err != nil {
		return err
	}
	waiting := run["status"] == "waiting"
	if run["activeAttemptId"] != t.run["activeAttemptId"] || !waiting && !settledCapture(run) || !waiting && run["checkpointId"] != nil {
		return nil
	}
	meta := changeMeta(run["id"], t.node["id"], run["providerInstanceId"], nil)
	driver := rawString(t.provider, "driver")
	item := object{"id": "turn-item:provider:" + launchIDPart(driver) + ":native-item:" + launchIDPart("checkpoint:"+rawString(p, "id")), "threadId": t.thread, "runId": run["id"], "nodeId": t.node["id"], "providerThreadId": t.provider["id"], "providerTurnId": t.node["providerTurnId"], "nativeItemRef": nil, "parentItemId": nil, "status": "completed", "title": nil, "startedAt": ts, "completedAt": ts, "updatedAt": ts, "type": "checkpoint", "checkpointId": p["id"], "scopeId": p["scopeId"], "files": p["files"]}
	changes = append(changes, threadChange{"turn-item.updated", ts, item, changeMeta(run["id"], t.node["id"], run["providerInstanceId"], driver), nil})
	// Stop may arrive after the provider ended but before Git finished.
	var stop []byte
	if waiting || run["status"] == "completed" {
		err = tx.QueryRow(`SELECT i.payload_json FROM orchestration_v2_projection_turn_items i WHERE thread_id=? AND run_id=? AND type='run_interrupt_request' AND NOT EXISTS (SELECT 1 FROM orchestration_v2_projection_turn_items WHERE thread_id=i.thread_id AND run_id=i.run_id AND type='run_interrupt_result') ORDER BY ordinal LIMIT 1`, t.thread, run["id"]).Scan(&stop)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if len(stop) > 0 {
		var req object
		if err = json.Unmarshal(stop, &req); err != nil {
			return err
		}
		result := interruptResult(threadChange{"turn-item.updated", ts, req, meta, nil}, t.node["providerTurnId"], req["message"])
		result.payload["startedAt"], result.payload["updatedAt"], result.payload["completedAt"] = ts, ts, ts
		changes = append(changes, result)
		run["status"], run["completedAt"] = "interrupted", ts
	} else if waiting {
		run["status"], run["completedAt"] = "completed", ts
	}
	run["checkpointId"] = p["id"]
	eventRun := maps.Clone(run)
	delete(eventRun, "delegatedCompletion")
	changes = append(changes, threadChange{"run.updated", ts, eventRun, meta, nil})
	if waiting || len(stop) > 0 {
		t.node["status"], t.node["completedAt"] = run["status"], ts
		changes = append(changes, threadChange{"node.updated", ts, t.node, meta, nil})
	}
	_, err = c.recordChanges(tx, changes, ts, 0)
	if err == nil && run["delegatedCompletion"] != nil {
		err = storeRun(tx, run)
	}
	return err
}

func (s *Server) captureRun(thread string, request object) error {
	ctx := s.ctx
	read, err := s.exportReaders.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	t, err := readCheckpointTarget(ctx, read, thread, rawString(request, "runId"), rawString(request, "scopeId"))
	read.Rollback()
	if err != nil || t == nil {
		return err
	}
	scopes := s.captureScopes(t.scope, t.project, t.worktree, t.sideChat)
	ts := now()
	events := make([][]threadChange, len(scopes))
	var p object
	s.eachCaptureScope(ctx, scopes, func(i int, scope captureScope) {
		if i == 0 {
			events[i], p, _ = t.snapshot(ctx, ts, scope, "")
			return
		}
		events[i] = s.snapshotRepository(ctx, t, scope, ts)
	})
	if err := ctx.Err(); err != nil {
		return err
	}
	var changes []threadChange
	for _, e := range events[1:] {
		changes = append(changes, e...)
	}
	changes = append(changes, events[0]...)
	queue := s.lockQueue(thread)
	defer queue.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = t.finish(tx, changes, p, ts); err != nil {
		return err
	}
	if err = tx.Commit(); err == nil {
		s.refreshIdentityAfterTurn(t.project)
		s.signalStream("thread/"+thread, false)
		s.notify("shell")
		for i, scope := range scopes {
			if i == 0 || len(events[i]) > 0 {
				s.jobs.Go(func() { s.changedStatus(rawString(scope.record, "cwd")) })
			}
		}
	}
	return err
}

func enqueueCheckpoint(tx *sql.Tx, thread string, run, scope any, ts string) error {
	id := "effect:checkpoint.capture:" + fmt.Sprint(run)
	_, err := tx.Exec(`INSERT INTO orchestration_v2_effect_outbox(effect_id,command_id,thread_id,effect_type,payload_json,status,attempt_count,available_at,created_at,updated_at)
	VALUES(?,?,?,'checkpoint.capture',json_object('type','checkpoint.capture','runId',?,'scopeId',?),'pending',0,?,?,?) ON CONFLICT(effect_id) DO NOTHING`, id, "command:"+id, thread, run, scope, ts, ts, ts)
	return err
}
