package server

import (
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"maps"
	"sync"
)

//go:embed codex_capabilities.json
var codexCapabilities json.RawMessage

//go:embed claude_capabilities.json
var claudeCapabilities json.RawMessage

//go:embed kiro_capabilities.json
var kiroCapabilities json.RawMessage

//go:embed acp_capabilities.json
var acpCapabilities json.RawMessage

//go:embed muse_capabilities.json
var museCapabilities json.RawMessage

//go:embed opencode_capabilities.json
var openCodeCapabilities json.RawMessage

func storeProviderSession(tx *sql.Tx, thread string, p object, attach bool) error {
	stored := maps.Clone(p)
	if _, ok := stored["extensionStatuses"]; !ok {
		stored["extensionStatuses"] = []any{}
	}
	_, err := tx.Exec(`INSERT INTO orchestration_v2_projection_provider_sessions(provider_session_id,thread_id,provider,driver,provider_instance_id,status,updated_at,payload_json) VALUES(?,?,?,?,?,?,?,?)
	ON CONFLICT(provider_session_id) DO UPDATE SET thread_id=excluded.thread_id,provider=excluded.provider,driver=excluded.driver,provider_instance_id=excluded.provider_instance_id,status=excluded.status,updated_at=excluded.updated_at,payload_json=excluded.payload_json`,
		p["id"], thread, p["providerInstanceId"], p["driver"], p["providerInstanceId"], p["status"], p["updatedAt"], jsonValue(stored))
	if err == nil && attach {
		_, err = tx.Exec("INSERT OR IGNORE INTO orchestration_v2_projection_provider_session_bindings(provider_session_id,thread_id) VALUES(?,?)", p["id"], thread)
	}
	return err
}

// The runtime generation belongs to the server process. Old bindings can outlive it.
type codexSessionState struct {
	mu   sync.Mutex
	open map[string]bool
}

func (t *turn) readProviderSession(tx *sql.Tx, ts string) (object, bool, error) {
	id := t.providerSessionID
	var raw string
	err := tx.QueryRow("SELECT payload_json FROM orchestration_v2_projection_provider_sessions WHERE provider_session_id=?", id).Scan(&raw)
	p := object{}
	if err == nil {
		if err = json.Unmarshal([]byte(raw), &p); err != nil {
			return nil, false, err
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, false, err
	}
	fresh := !t.s.codexSession.open[id] || len(p) == 0 || !liveSession(p)
	if fresh {
		caps := codexCapabilities
		if t.driver == "muse" {
			caps = museCapabilities
		} else if t.driver == "opencode" {
			caps = openCodeCapabilities
		} else if t.driver == "kiro" {
			caps = kiroCapabilities
		} else if usesACP(t.driver) || t.driver == "pi" {
			caps = acpCapabilities
		} else if t.driver == "claudeAgent" {
			caps = claudeCapabilities
		}
		p = object{"id": id, "driver": t.driver, "providerInstanceId": t.selection["instanceId"], "status": "ready", "cwd": t.cwd, "model": t.selection["model"], "createdAt": ts, "updatedAt": ts, "lastError": nil, "capabilities": caps}
	}
	if len(arrayField(p, "extensionStatuses")) == 0 {
		delete(p, "extensionStatuses")
	}
	return p, fresh, nil
}

func codexSessionOwners(tx *sql.Tx, id string) ([]string, error) {
	rows, err := tx.Query("SELECT thread_id FROM orchestration_v2_projection_provider_session_bindings WHERE provider_session_id=? ORDER BY rowid", id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var owners []string
	for rows.Next() {
		var owner string
		if err = rows.Scan(&owner); err != nil {
			return nil, err
		}
		owners = append(owners, owner)
	}
	return owners, rows.Err()
}

type sessionStage int

const (
	sessionAttach sessionStage = iota
	sessionResume
	sessionResumed
	sessionTurnReady
)

// Resume progress belongs to the shared session. A turn's initial status is
// published only on the thread starting that turn.
func (t *turn) publishProviderSession(stage sessionStage) error {
	state := &t.s.codexSession
	state.mu.Lock()
	defer state.mu.Unlock()
	tx, err := t.s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = t.checkStart(tx); err != nil {
		return err
	}
	ts := now()
	p, fresh, err := t.readProviderSession(tx, ts)
	if err != nil {
		return err
	}
	thread := rawString(t.thread, "id")
	id := rawString(p, "id")
	meta := changeMeta(nil, nil, p["providerInstanceId"], t.driver)
	var bound bool
	if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_provider_session_bindings WHERE provider_session_id=? AND thread_id=?)", id, thread).Scan(&bound); err != nil {
		return err
	}
	opening := stage == sessionAttach || stage == sessionResume
	if opening && (fresh || !bound) {
		if err = storeSystemThreadChange(tx, thread, threadChange{"provider-session.attached", ts, p, meta, nil}); err != nil {
			return err
		}
	}
	var owners []string
	switch stage {
	case sessionResume, sessionResumed:
		delete(p, "startupPhase")
		if stage == sessionResume {
			p["startupPhase"] = "resume"
		}
		p["updatedAt"] = ts
		owners, err = codexSessionOwners(tx, id)
		if err != nil {
			return err
		}
	case sessionTurnReady:
		if bound {
			owners = []string{thread}
		}
	}
	for _, owner := range owners {
		if err = storeSystemThreadChange(tx, owner, threadChange{"provider-session.updated", ts, p, meta, nil}); err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if state.open == nil {
		state.open = make(map[string]bool)
	}
	state.open[id] = true
	for _, owner := range owners {
		if owner != thread {
			t.s.signalStream("thread/"+owner, false)
		}
	}
	t.changed()
	return nil
}
