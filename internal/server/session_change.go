package server

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"t3go/internal/codex"
)

func codexSessionID(instance string) string {
	return "provider-session:provider-instance:" + launchIDPart(instance) + ":shared"
}

func newProviderSessionID(driver, instance, thread string) string {
	if driver == "claudeAgent" || driver == "pi" || usesACP(driver) {
		return "provider-session:provider-instance:" + launchIDPart(instance) + ":thread:" + launchIDPart(thread) + ":" + uuid.NewString()
	}
	return codexSessionID(instance)
}

type liveCodexControl struct {
	client                            *codex.Client
	native, turn, provider, sessionID string
	work                              map[string]bool
	ended                             chan struct{}
	modelContext                      *codexTurnContext
}

func runningModelTarget(tx *sql.Tx, thread string) (object, object, error) {
	runs, err := storedObjects(tx, "OrchestrationV2RunJson", "SELECT payload_json FROM orchestration_v2_projection_runs WHERE thread_id=? AND status='running' ORDER BY ordinal LIMIT 1", thread)
	if err != nil || len(runs) == 0 {
		return nil, nil, err
	}
	r := runs[0]
	providers, err := storedObjects(tx, "OrchestrationV2ProviderThreadJson", "SELECT payload_json FROM orchestration_v2_projection_provider_threads WHERE provider_thread_id=?", r["providerThreadId"])
	if err != nil {
		return nil, nil, err
	}
	turns, err := storedObjects(tx, "OrchestrationV2ProviderTurnJson", "SELECT payload_json FROM orchestration_v2_projection_provider_turns WHERE provider_thread_id=? AND run_attempt_id=? AND node_id=? AND status='running' LIMIT 1", r["providerThreadId"], r["activeAttemptId"], r["rootNodeId"])
	if err != nil || len(providers) == 0 || len(turns) == 0 {
		return nil, nil, err
	}
	return r, providers[0], nil
}

func (s *Server) liveModelTarget(thread string, run, provider object) *liveCodexControl {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.runs[thread]
	if t == nil || t.session == nil || t.id != run["id"] || t.session.provider != provider["id"] || provider["providerSessionId"] != t.session.sessionID {
		return nil
	}
	return t.session
}

func (s *Server) detachingBackgroundWork(thread string, changes []threadChange) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.runs[thread]
	if t == nil || t.session == nil || len(t.session.work) == 0 {
		return false
	}
	for _, change := range changes {
		if change.payload["providerSessionId"] == t.session.sessionID {
			return true
		}
	}
	return false
}

func (t *turn) trackCodexWork(f codex.Frame) {
	if f.Method != "item/started" && f.Method != "item/completed" {
		return
	}
	item := asObject(f.Params["item"])
	id := rawString(item, "id")
	if id == "" {
		return
	}
	switch item["type"] {
	case "commandExecution", "dynamicToolCall", "imageGeneration":
	default:
		return
	}
	t.s.mu.Lock()
	defer t.s.mu.Unlock()
	if t.session != nil {
		if f.Method == "item/started" {
			t.session.work[id] = true
		} else {
			delete(t.session.work, id)
		}
	}
}

func (s *Server) deliverSessionChange(thread string, req object) error {
	if req["type"] == applyThreadTitle {
		return s.applyActiveThreadTitle(thread, rawString(req, "title"))
	}
	if req["revokeMcpCredential"] == true {
		s.mcpThreads.mu.Lock()
		if c := s.mcpThreads.threads[thread]; c != nil {
			s.mcpThreads.remove(c)
		}
		s.mcpThreads.mu.Unlock()
	}
	s.mu.Lock()
	t := s.runs[thread]
	var session *liveCodexControl
	if t != nil {
		session = t.session
	}
	s.mu.Unlock()
	if session == nil || session.sessionID != req["providerSessionId"] {
		return nil
	}
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	if req["type"] == "provider-session.detach" {
		// A shared Codex session can still serve sibling threads.
		_ = session.client.Control(ctx, "turn/interrupt", object{"threadId": session.native, "turnId": session.turn})
		_ = session.client.Control(ctx, "thread/unsubscribe", object{"threadId": session.native})
		return nil
	}
	tx, err := s.exportReaders.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	r, p, err := runningModelTarget(tx, thread)
	if err != nil {
		return err
	}
	if p["id"] != req["providerThreadId"] || s.liveModelTarget(thread, r, p) != session {
		return nil
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if tier := codexServiceTier(asObject(req["modelSelection"])); tier != "" {
		if err = session.client.Control(ctx, "thread/settings/update", object{"threadId": session.native, "serviceTier": tier}); err != nil && s.ctx.Err() == nil {
			fmt.Fprintln(os.Stderr, "Codex service tier:", err)
		}
	}
	return nil
}

func (s *Server) applyActiveThreadTitle(thread, title string) error {
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	tx, err := s.exportReaders.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stored, err := threadRow(tx, thread)
	if err != nil {
		return err
	}
	providers, err := storedObjects(tx, "OrchestrationV2ProviderThreadJson", "SELECT payload_json FROM orchestration_v2_projection_provider_threads WHERE thread_id=?", thread)
	if err != nil {
		return err
	}
	p := recordWithField(providers, "id", stored["activeProviderThreadId"])
	native := rawString(asObject(p["nativeThreadRef"]), "nativeId")
	if err := tx.Commit(); err != nil {
		return err
	}
	if native == "" || p["providerSessionId"] == nil {
		return nil
	}
	s.mu.Lock()
	var live *liveCodexControl
	if t := s.runs[thread]; t != nil {
		live = t.session
	}
	s.mu.Unlock()
	if live != nil && live.sessionID == p["providerSessionId"] && live.native == native {
		// Unsupported native renames leave the application's title in place.
		_ = live.client.Control(ctx, "thread/name/set", object{"threadId": native, "name": title})
	}
	return nil
}

func modelOption(model object, name string) any {
	for _, entry := range arrayField(model, "options") {
		if opt := asObject(entry); opt["id"] == name {
			return opt["value"]
		}
	}
	return nil
}
func codexServiceTier(model object) string {
	if tier, ok := modelOption(model, "serviceTier").(string); ok {
		return tier
	}
	if modelOption(model, "fastMode") == true {
		return "fast"
	}
	return ""
}
func applyCodexSelection(params, model object, interaction string) {
	effort, _ := modelOption(model, "reasoningEffort").(string)
	if effort == "" && strings.TrimPrefix(rawString(model, "model"), "openai.") == "gpt-6-astra" {
		effort = "medium"
	}
	settings := object{"model": model["model"]}
	if effort != "" {
		params["effort"], settings["reasoning_effort"] = effort, effort
	}
	if tier := codexServiceTier(model); tier != "" {
		params["serviceTier"] = tier
	}
	params["collaborationMode"] = object{"mode": interaction, "settings": settings}
}
