package server

import (
	"database/sql"
	"fmt"
	"maps"
	"regexp"
	"strings"
	"time"
)

type preparedRun struct {
	attempt, node, item object
	portableFork        object
}

func (t *turn) prepareMessageThread(tx *sql.Tx, cmd object, ts string) error {
	for _, change := range messageThreadChanges(t.thread, cmd, ts) {
		if err := saveThreadProjection(tx, change.thread); err != nil {
			return err
		}
		if _, err := appendCommandEvent(tx, rawString(t.thread, "id"), rawString(cmd, "commandId"), change.kind, ts, t.thread["providerInstanceId"], change.thread); err != nil {
			return err
		}
	}
	return t.seedConversationTitle(tx, cmd, ts)
}

var placeholderTitle = regexp.MustCompile(` thread [0-9]+$`)

func (t *turn) seedConversationTitle(tx *sql.Tx, cmd object, ts string) error {
	seed, ok := cmd["titleSeed"].(string)
	if !ok || t.thread["titleRenamed"] == true || maintenanceMessage(cmd) {
		return nil
	}
	title := strings.TrimSpace(rawString(t.thread, "title"))
	chosen := title != "" && title != "New thread" && title != strings.TrimSpace(seed) && !placeholderTitle.MatchString(title)
	if chosen && t.thread["forkedFrom"] == nil && asObject(t.thread["lineage"])["sideChat"] != true {
		return nil
	}
	id, command := rawString(t.thread, "id"), rawString(cmd, "commandId")
	var hasMessages bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_messages WHERE thread_id=?)", id).Scan(&hasMessages); err != nil || hasMessages {
		return err
	}
	t.thread["title"], t.thread["titleRegeneration"], t.thread["updatedAt"] = seed, object{"requestId": command, "startedAt": ts}, ts
	c := sidebarCommand{thread: id, id: command, op: "message.dispatch"}
	change := threadChange{"thread.metadata-updated", ts, t.thread, changeMeta(nil, nil, t.thread["providerInstanceId"], nil), t.thread}
	if _, err := c.applyChangeBatch(tx, []threadChange{change}, ts, 0); err != nil {
		return err
	}
	effect := object{"type": "thread-title.generate", "kind": object{"type": "initial", "messageId": cmd["messageId"]}}
	return enqueueLocalEffect(tx, c, "thread-title.generate", effect, "", ts)
}

func maintenanceMessage(cmd object) bool {
	text := strings.ToLower(strings.TrimSpace(rawString(cmd, "text")))
	return len(arrayField(cmd, "attachments")) == 0 && (text == "/compact" || text == "/logout")
}

func messageThreadChanges(thread, cmd object, ts string) []threadChange {
	var changes []threadChange
	emit := func(kind string) {
		snapshot := maps.Clone(thread)
		changes = append(changes, threadChange{kind, ts, snapshot, changeMeta(nil, nil, thread["providerInstanceId"], nil), snapshot})
	}
	if thread["lastVisitedAt"] == nil && !maintenanceMessage(cmd) {
		timestamp, _ := time.Parse(time.RFC3339Nano, ts)
		thread["lastVisitedAt"] = iso(timestamp.Add(-time.Millisecond))
		emit("thread.metadata-updated")
	}
	if override := thread["settledOverride"]; override != nil {
		anchor := thread["unsettledAt"]
		if override != "active" {
			anchor = ts
		}
		thread["settledOverride"], thread["settledAt"], thread["unsettledAt"], thread["updatedAt"] = nil, nil, anchor, ts
		emit("thread.unsettled")
	}
	if thread["snoozedUntil"] != nil && cmd["notification"] == nil && cmd["delegatedCompletion"] == nil && cmd["scheduledTaskId"] == nil {
		thread["snoozedUntil"], thread["snoozedAt"], thread["updatedAt"] = nil, nil, ts
		emit("thread.unsnoozed")
	}
	return changes
}

func (t *turn) startExecution(tx *sql.Tx, cmd string, workspace bool, settings object) error {
	r := t.run
	id := str(t.thread, "id")
	rid := fmt.Sprintf("run:thread:%s:ordinal:%d", launchIDPart(id), r["ordinal"])
	r["id"] = rid
	root := "node:run:" + launchIDPart(rid) + ":root"
	attempt := "run-attempt:run:" + launchIDPart(rid) + ":attempt:1"
	r["rootNodeId"] = root
	ts := rawString(r, "requestedAt")
	pending, err := pendingMerges(tx, id)
	if err != nil {
		return err
	}
	provider, handoff, err := t.selectTurnProvider(tx, settings, ts, len(pending) > 0)
	if err != nil {
		return err
	}
	fork, err := t.portableForkHandoff(tx, provider, ts)
	if err != nil {
		return err
	}
	if fork != nil {
		handoff = fork
		if _, err := t.storeForkStage(tx, cmd, fork.transfer); err != nil {
			return err
		}
	}
	pt := rawString(provider, "id")
	t.native = rawString(asObject(provider["nativeThreadRef"]), "nativeId")
	if !workspace || t.thread["activeProviderThreadId"] != pt {
		if provider["firstRunOrdinal"] == nil {
			provider["firstRunOrdinal"] = r["ordinal"]
		}
		provider["lastRunOrdinal"], provider["updatedAt"] = r["ordinal"], ts
		if provider["providerSessionId"] == nil {
			provider["providerSessionId"] = newProviderSessionID(t.driver, rawString(r, "providerInstanceId"), id)
		}
		if err := storeProviderThread(tx, provider); err != nil {
			return err
		}
		if _, err := event(tx, id, cmd, "provider-thread.updated", provider, r["providerInstanceId"]); err != nil {
			return err
		}
	}
	merge, err := t.prepareMergeBack(tx, pending, provider, ts)
	if err != nil {
		return err
	}
	if handoff != nil || merge != nil {
		c := sidebarCommand{thread: id, id: cmd, op: "message.dispatch"}
		meta := changeMeta(rid, nil, r["providerInstanceId"], nil)
		var changes []threadChange
		if handoff != nil {
			if fork == nil {
				changes = append(changes, threadChange{"context-transfer.created", ts, handoff.transfer, meta, nil})
			}
			changes = append(changes, threadChange{"context-handoff.updated", ts, handoff.record, meta, nil})
			r["contextHandoffId"] = handoff.record["id"]
		}
		if merge != nil {
			changes = append(changes, threadChange{"context-handoff.updated", ts, merge.record, meta, nil}, threadChange{"context-transfer.updated", ts, merge.transfer, meta, nil})
			if handoff == nil {
				r["contextHandoffId"] = merge.record["id"]
			}
			if fork == nil {
				if handoff != nil {
					for _, key := range []string{"title", "fromModelSelections", "fromProviderInstanceIds"} {
						merge.item[key] = handoff.item[key]
					}
				}
				handoff = merge
			}
		}
		if _, err := c.applyChangeBatch(tx, changes, ts, 0); err != nil {
			return err
		}
	}
	t.thread["activeProviderThreadId"] = pt
	if _, err := tx.Exec("UPDATE orchestration_v2_projection_threads SET active_provider_thread_id=?,payload_json=? WHERE thread_id=?", pt, jsonValue(t.thread), id); err != nil {
		return err
	}
	r["providerThreadId"], r["activeAttemptId"], r["queuePosition"] = pt, attempt, nil
	t.prepared = newPendingExecution(r)
	if fork != nil {
		t.prepared.portableFork = consumedFork(fork.transfer, ts)
	}
	state := "starting"
	if workspace {
		state = "preparing"
		t.prepared.item = object{"id": "turn-item:provider:" + t.driver + ":native-item:" + launchIDPart("workspace-preparation:"+rid), "threadId": id, "runId": rid, "nodeId": root, "providerThreadId": pt, "providerTurnId": nil, "nativeItemRef": nil, "parentItemId": nil, "status": "running", "title": "Preparing workspace", "startedAt": ts, "updatedAt": ts, "completedAt": nil, "type": "command_execution", "input": "Preparing workspace"}
	} else {
		t.prepared.node["checkpointScopeId"] = "checkpoint-scope:thread:" + launchIDPart(id) + ":name:root"
	}
	if _, err := t.setRun(tx, state, cmd); err != nil {
		return err
	}
	if err := t.prepared.setExecution(tx, cmd, "pending"); err != nil {
		return err
	}
	if !workspace {
		if err := t.openCheckpointScope(tx, cmd, ts); err != nil {
			return err
		}
	}
	if handoff != nil && (fork == nil || asObject(t.thread["lineage"])["sideChat"] != true) {
		_, err := putTurnItem(tx, cmd, handoff.item, r["providerInstanceId"])
		return err
	}
	return nil
}

func newPendingExecution(r object) *preparedRun {
	id, rid, pt, root, attempt := r["threadId"], r["id"], r["providerThreadId"], r["rootNodeId"], r["activeAttemptId"]
	return &preparedRun{
		attempt: object{"id": attempt, "runId": rid, "attemptOrdinal": 1, "rootNodeId": root, "providerInstanceId": r["providerInstanceId"], "providerThreadId": pt, "providerTurnId": nil, "reason": "initial", "status": "pending", "startedAt": nil, "completedAt": nil},
		node:    object{"id": root, "threadId": id, "runId": rid, "parentNodeId": nil, "rootNodeId": root, "kind": "root_turn", "status": "pending", "countsForRun": true, "providerThreadId": pt, "providerTurnId": nil, "nativeItemRef": nil, "runtimeRequestId": nil, "checkpointScopeId": nil, "startedAt": nil, "completedAt": nil},
	}
}

func (t *turn) openCheckpointScope(tx *sql.Tx, cmd, ts string) error {
	n := t.prepared.node
	scope := rootCheckpointScope(n, t.cwd, ts)
	err := storeCheckpointScope(tx, scope)
	if err != nil {
		return err
	}
	_, err = event(tx, str(n, "threadId"), cmd, "checkpoint-scope.created", scope, t.run["providerInstanceId"])
	return err
}

func rootCheckpointScope(n object, cwd string, created any) object {
	return object{"id": n["checkpointScopeId"], "threadId": n["threadId"], "runId": n["runId"], "nodeId": n["id"], "parentScopeId": nil, "providerThreadId": n["providerThreadId"], "kind": "root_run", "ordinalWithinParent": 0, "advancesAppRunCount": true, "cwd": cwd, "createdAt": created}
}

func storeCheckpointScope(tx *sql.Tx, scope object) error {
	_, err := tx.Exec(`INSERT INTO orchestration_v2_projection_checkpoint_scopes(scope_id,thread_id,run_id,node_id,provider_thread_id,kind,ordinal_within_parent,advances_app_run_count,created_at,payload_json) VALUES(?,?,?,?,?,?,?,?,?,?) ON CONFLICT(scope_id) DO UPDATE SET thread_id=excluded.thread_id,kind=excluded.kind,ordinal_within_parent=excluded.ordinal_within_parent,advances_app_run_count=excluded.advances_app_run_count,run_id=excluded.run_id,node_id=excluded.node_id,provider_thread_id=excluded.provider_thread_id,created_at=excluded.created_at,payload_json=excluded.payload_json`, scope["id"], scope["threadId"], scope["runId"], scope["nodeId"], scope["providerThreadId"], scope["kind"], scope["ordinalWithinParent"], scope["advancesAppRunCount"], scope["createdAt"], jsonValue(scope))
	return err
}

func (p *preparedRun) setExecution(tx *sql.Tx, cmd, status string) error {
	if err := p.writeAttempt(tx, cmd, status); err != nil {
		return err
	}
	return p.writeNode(tx, cmd)
}

func (p *preparedRun) writeAttempt(tx *sql.Tx, cmd, status string) error {
	a, n := p.attempt, p.node
	kind := "run-attempt.updated"
	if status == "pending" {
		kind = "run-attempt.created"
	} else if status == "running" {
		a["startedAt"], n["startedAt"] = now(), now()
	} else {
		a["completedAt"], n["completedAt"] = now(), now()
	}
	a["status"], n["status"] = status, status
	err := storeAttempt(tx, str(n, "threadId"), a)
	if err != nil {
		return err
	}
	_, err = event(tx, str(n, "threadId"), cmd, kind, a, a["providerInstanceId"])
	return err
}

func (p *preparedRun) writeNode(tx *sql.Tx, cmd string) error {
	n := p.node
	err := storeNode(tx, n)
	if err != nil {
		return err
	}
	_, err = event(tx, str(n, "threadId"), cmd, "node.updated", n, p.attempt["providerInstanceId"])
	return err
}
func storeTurnItem(tx *sql.Tx, item object) error {
	_, err := tx.Exec(`INSERT INTO orchestration_v2_projection_turn_items(turn_item_id,thread_id,run_id,node_id,provider_thread_id,ordinal,type,status,updated_at,payload_json) VALUES(?,?,?,?,?,?,?,?,?,?) ON CONFLICT(turn_item_id) DO UPDATE SET thread_id=excluded.thread_id,run_id=excluded.run_id,node_id=excluded.node_id,provider_thread_id=excluded.provider_thread_id,ordinal=excluded.ordinal,status=excluded.status,updated_at=excluded.updated_at,payload_json=excluded.payload_json`, item["id"], item["threadId"], item["runId"], item["nodeId"], item["providerThreadId"], item["ordinal"], item["type"], item["status"], item["updatedAt"], jsonValue(item))
	return err
}

func putTurnItem(tx *sql.Tx, cmd string, item object, instance any) (int64, error) {
	if err := positionUpdatedItem(tx, str(item, "threadId"), item); err != nil {
		return 0, err
	}
	err := storeTurnItem(tx, item)
	if err != nil {
		return 0, err
	}
	return event(tx, str(item, "threadId"), cmd, "turn-item.updated", item, instance)
}

func (t *turn) recordPreparation(command, stage string, failure error) error {
	tx, err := t.s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := t.checkStart(tx); err != nil {
		return err
	}
	p := t.prepared
	ts := now()
	it := p.item
	it["updatedAt"] = ts
	var cmd, kind string
	switch stage {
	case "checkout":
		cmd, kind = command+":progress:worktree", "prepared-run.progress"
		it["title"] = "Preparing worktree"
	case "setup":
		cmd, kind = command+":progress:setup", "prepared-run.progress"
		it["title"] = "Starting setup script"
	case "ready":
		cmd, kind = command+":release", "prepared-run.release"
		p.node["checkpointScopeId"] = "checkpoint-scope:thread:" + launchIDPart(str(t.thread, "id")) + ":name:root"
		if err = t.openCheckpointScope(tx, cmd, ts); err != nil {
			return err
		}
		if err = p.writeNode(tx, cmd); err != nil {
			return err
		}
		it["output"] = "Workspace preparation completed."
		it["status"], it["title"], it["exitCode"], it["completedAt"] = "completed", "Workspace ready", 0, ts
	case "failed":
		cmd, kind = command+":fail", "prepared-run.fail"
		msg := taskErrorDetail(failure)
		it["status"], it["title"], it["output"], it["exitCode"], it["completedAt"] = "failed", "Workspace preparation failed", msg, 1, ts
		if err = p.setExecution(tx, cmd, "failed"); err != nil {
			return err
		}
	}
	seq, err := putTurnItem(tx, cmd, it, t.run["providerInstanceId"])
	if err != nil {
		return err
	}
	if stage == "ready" {
		seq, err = t.setRun(tx, "starting", cmd)
		if err != nil {
			return err
		}
	}
	if stage == "failed" {
		errorItem := maps.Clone(it)
		delete(errorItem, "input")
		delete(errorItem, "exitCode")
		delete(errorItem, "output")
		errorItem["id"] = "turn-item:provider:" + t.driver + ":native-item:" + launchIDPart("workspace-preparation-failure:"+str(t.run, "id"))
		errorItem["type"], errorItem["startedAt"] = "error", ts
		errorItem["failure"] = object{"class": "validation_error", "message": it["output"], "code": "workspace_preparation_failed", "retryable": false}
		if _, err = putTurnItem(tx, cmd, errorItem, t.run["providerInstanceId"]); err != nil {
			return err
		}
		seq, err = t.setRun(tx, "failed", cmd)
		if err != nil {
			return err
		}
	}
	if _, err = tx.Exec(`INSERT INTO orchestration_command_receipts(command_id,aggregate_kind,aggregate_id,accepted_at,result_sequence,status,command_type) VALUES(?,'thread',?,?,?,'accepted',?)`, cmd, t.thread["id"], ts, seq, kind); err != nil {
		return err
	}
	if err = tx.Commit(); err == nil {
		t.changed()
	}
	return err
}
