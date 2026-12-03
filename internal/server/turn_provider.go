package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"time"
)

// An acknowledged native turn prevents restart recovery from queuing the same input again.
func (t *turn) acceptProviderTurn(native object) error {
	id := rawString(native, "id")
	if id == "" {
		return errors.New("Codex returned an empty turn id")
	}
	if t.providerTurn != nil {
		if asObject(t.providerTurn["nativeTurnRef"])["nativeId"] != id {
			return errors.New("Codex turn does not match the current attempt")
		}
		return nil
	}
	tx, err := t.s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := t.checkStart(tx); err != nil {
		return err
	}
	var ordinal int
	if err = tx.QueryRow("SELECT coalesce(max(ordinal),0)+1 FROM orchestration_v2_projection_provider_turns WHERE provider_thread_id=?", t.run["providerThreadId"]).Scan(&ordinal); err != nil {
		return err
	}
	ts := now()
	started := ts
	if seconds, ok := native["startedAt"].(float64); ok {
		started = iso(time.UnixMilli(int64(seconds * 1000)))
	}
	canonical := id
	if usesACP(t.driver) {
		id += ":turn:" + strconv.Itoa(ordinal)
		canonical = "provider-instance:" + rawString(t.selection, "instanceId") + ":" + id
	}
	strength := "strong"
	if t.driver == "claudeAgent" || usesACP(t.driver) || t.driver == "pi" || t.driver == "opencode" {
		strength = "weak"
	}
	p := object{"id": "provider-turn:provider:" + t.driver + ":native-turn:" + launchIDPart(canonical), "providerThreadId": t.run["providerThreadId"], "nodeId": t.run["rootNodeId"], "runAttemptId": t.run["activeAttemptId"], "nativeTurnRef": object{"driver": t.driver, "nativeId": id, "strength": strength}, "ordinal": ordinal, "status": "running", "startedAt": started, "completedAt": nil}
	if err = t.writeProviderTurn(tx, p, ts); err != nil {
		return err
	}
	if err = t.completeStartEffect(tx, ts); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	t.providerTurn = p
	t.changed()
	if asObject(t.thread["lineage"])["relationshipToParent"] == "subagent" {
		t.s.requestTaskWakes()
	}
	t.deliverParkedSteers()
	return nil
}

func (t *turn) finishProviderTurn(tx *sql.Tx, state, ts string) error {
	for _, r := range t.replies {
		if r.text == "" {
			continue
		}
		if err := t.writeProviderReply(tx, r, true); err != nil {
			return err
		}
	}
	p := t.providerTurn
	if p == nil {
		return nil
	}
	p["status"], p["completedAt"] = state, ts
	if p["turnTokenUsage"] == nil {
		p["turnTokenUsage"] = object{"usageScope": "main_agent", "hasSubagents": false, "usageStatus": "unavailable"}
	}
	return t.writeProviderTurn(tx, p, ts)
}

func (t *turn) writeProviderTurn(tx *sql.Tx, p object, ts string) error {
	return storeSystemThreadChange(tx, rawString(t.thread, "id"), threadChange{"provider-turn.updated", ts, p, changeMeta(t.run["id"], p["nodeId"], t.run["providerInstanceId"], t.driver), nil})
}

func storeProviderTurn(tx *sql.Tx, thread string, p object) error {
	_, err := tx.Exec(`INSERT INTO orchestration_v2_projection_provider_turns(provider_turn_id,thread_id,provider_thread_id,node_id,run_attempt_id,ordinal,status,started_at,completed_at,payload_json) VALUES(?,?,?,?,?,?,?,?,?,?)
 ON CONFLICT(provider_turn_id) DO UPDATE SET thread_id=excluded.thread_id,provider_thread_id=excluded.provider_thread_id,node_id=excluded.node_id,run_attempt_id=excluded.run_attempt_id,ordinal=excluded.ordinal,status=excluded.status,started_at=excluded.started_at,completed_at=excluded.completed_at,payload_json=excluded.payload_json`, p["id"], thread, p["providerThreadId"], p["nodeId"], p["runAttemptId"], p["ordinal"], p["status"], p["startedAt"], p["completedAt"], jsonValue(p))
	return err
}

func codexThreadEventFields(p object) {
	// The projection stores defaults for fields that the native thread omitted.
	for _, k := range []string{"nativeMetadata", "goal"} {
		if p[k] == nil {
			delete(p, k)
		}
	}
	if len(arrayField(p, "pendingBackgroundTasks")) == 0 {
		delete(p, "pendingBackgroundTasks")
	}
}

func (t *turn) idleProviderThread(tx *sql.Tx) error {
	var raw []byte
	err := tx.QueryRow("SELECT payload_json FROM orchestration_v2_projection_provider_threads WHERE provider_thread_id=? AND status='active' AND last_run_ordinal=?", t.run["providerThreadId"], t.run["ordinal"]).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var p object
	if err = json.Unmarshal(raw, &p); err != nil {
		return err
	}
	ts := now()
	p["status"], p["updatedAt"] = "idle", ts
	if t.driver == "claudeAgent" && (t.providerTurn["status"] == "completed" || claudeTurnCursor(t.providerTurn) != "") {
		p["nativeConversationHeadRef"] = nil
	}
	codexThreadEventFields(p)
	return storeSystemThreadChange(tx, rawString(t.thread, "id"), threadChange{"provider-thread.updated", ts, p, changeMeta(nil, nil, p["providerInstanceId"], nil), nil})
}

func (t *turn) completeStartEffect(tx *sql.Tx, ts string) error {
	if t.startEffect == "" {
		return nil
	}
	_, err := tx.Exec("UPDATE orchestration_v2_effect_outbox SET status='succeeded',completed_at=?,updated_at=?,lease_owner=NULL WHERE effect_id=? AND status='running'", ts, ts, t.startEffect)
	return err
}
