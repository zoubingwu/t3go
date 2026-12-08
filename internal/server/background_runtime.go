package server

import (
	"cmp"
	"context"
	"database/sql"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"t3go/internal/codex"
)

const predictionPrompt = "Predict the next message the user will send in this conversation. Reply with only that message, written as the user would type it, in under 20 words. Do not use tools. If there is no clear next step, reply with nothing."

func (t *turn) promptSuggestions() bool {
	if t.thread["delegatedFrom"] != nil || asObject(t.thread["lineage"])["relationshipToParent"] == "subagent" || t.messageOrigin["delegatedCompletion"] != nil {
		return false
	}
	settings, err := t.s.runtimeSettings()
	return err == nil && settings["promptSuggestionsEnabled"] == true
}

func (t *turn) codexPromptSample(client *codex.Client, native string, closeClient func()) func(bool) {
	s := t.s
	thread, run := rawString(t.thread, "id"), t.id
	params := object{"threadId": native, "expectedTurnId": asObject(t.providerTurn["nativeTurnRef"])["nativeId"], "prompt": predictionPrompt, "effort": "low"}
	return func(completed bool) {
		s.mu.Lock()
		current := completed && s.runs[thread] == t
		if current {
			s.promptSuggestions.Store(thread, t)
		}
		s.mu.Unlock()
		if !current {
			closeClient()
			return
		}
		client.Event = nil
		client.InterruptAck, client.RestartRejected = nil, nil
		s.jobs.Go(func() {
			defer closeClient()
			defer s.promptSuggestions.CompareAndDelete(thread, t)
			result, err := client.CallWithTimeout("thread/sample", params, 3*time.Second)
			text := strings.TrimSpace(rawString(result, "text"))
			if err == nil && text != "" && !strings.HasPrefix(text, "Delegated task") {
				s.promptSuggestions.CompareAndSwap(thread, t, object{"runId": run, "text": utf16Prefix(text, 1024)})
			}
		})
	}
}

func (t *turn) savePromptSuggestion(text string) {
	text = strings.TrimSpace(text)
	if text == "" || strings.HasPrefix(text, "Delegated task") {
		return
	}
	t.s.mu.Lock()
	defer t.s.mu.Unlock()
	if thread := rawString(t.thread, "id"); t.s.runs[thread] == t {
		t.s.promptSuggestions.Store(thread, object{"runId": t.id, "text": utf16Prefix(text, 1024)})
	}
}

func (c *socket) streamPromptSuggestion(ctx context.Context, f rpcFrame, acks <-chan struct{}) {
	if !c.allowed(f.ID, "orchestration:read") {
		return
	}
	id := rawString(f.Payload, "threadId")
	if id == "" {
		c.fail(f.ID, object{"_tag": "Die", "defect": "threadId is required"})
		return
	}
	var window chunkWindow
	var last string
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		value, _ := c.promptSuggestions.Load(id)
		suggestion, _ := value.(object)
		encoded := jsonValue(suggestion)
		if encoded != last {
			if !window.acquire(ctx, acks) || c.write(object{"_tag": "Chunk", "requestId": f.ID, "values": []any{suggestion}}) != nil {
				return
			}
			last = encoded
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Server) watchKeepAwake() {
	var release context.CancelFunc
	var exited <-chan struct{}
	defer func() {
		if release != nil {
			release()
			<-exited
		}
	}()
	for {
		s.mu.Lock()
		active := len(s.runs) != 0
		s.mu.Unlock()
		settings, err := s.runtimeSettings()
		want := active && err == nil && settings["keepAwakeWhileAgentsWork"] != false
		if want && release == nil {
			ctx, cancel := context.WithCancel(s.ctx)
			done := make(chan struct{})
			release, exited = cancel, done
			go func() { defer close(done); inhibitIdleSleep(ctx) }()
		} else if !want && release != nil {
			release()
			<-exited
			release, exited = nil, nil
		}
		if !waitStorage(s.ctx, 2*time.Second) {
			return
		}
	}
}

func inhibitIdleSleep(ctx context.Context) {
	switch runtime.GOOS {
	case "windows":
		inhibitWindowsSleep(ctx)
	case "darwin":
		_ = exec.CommandContext(ctx, "/usr/bin/caffeinate", "-i").Run()
	case "linux":
		// EOF releases the inhibitor even on abrupt server exit.
		cmd := exec.CommandContext(ctx, "systemd-inhibit", "--what=idle:sleep", "--mode=block", "--who=T3 Code", "--why=Agents are working", "cat")
		reader, writer, err := os.Pipe()
		if err != nil {
			return
		}
		defer reader.Close()
		defer writer.Close()
		cmd.Stdin = reader
		if err := cmd.Start(); err == nil {
			stop := context.AfterFunc(ctx, func() { writer.Close() })
			defer stop()
			_ = cmd.Wait()
		}
	}
}

func (t *turn) scheduleIdleCompact() {
	if t.driver != "claudeAgent" || t.cacheExpires.IsZero() || t.cacheInput < 200000 {
		return
	}
	t.s.jobs.Go(func() {
		if !waitStorage(t.s.ctx, max(0, time.Until(t.cacheExpires.Add(-2*time.Minute)))) || !time.Now().Before(t.cacheExpires) {
			return
		}
		threadID := rawString(t.thread, "id")
		settings, err := t.s.runtimeSettings()
		if err != nil {
			return
		}
		mode := idleCompactionMode(settings)
		instance := asObject(asObject(settings["providerInstances"])[rawString(t.selection, "instanceId")])
		if override := rawString(asObject(instance["config"]), "idleCompaction"); override != "" && override != "default" {
			mode = override
		}
		if mode != "beforeCacheExpires" || !projectProviderEnabled(settings, rawString(t.thread, "projectId"), rawString(t.selection, "instanceId")) {
			return
		}
		_, _ = t.s.beginTurn(object{"type": "message.dispatch", "threadId": threadID, "commandId": "server:idle-compact:" + threadID + ":" + t.id,
			"messageId": "idle-compact:" + threadID + ":" + t.id, "createdBy": "agent", "creationSource": "server",
			"text": "/compact", "attachments": []any{}, "idleCompaction": "beforeCacheExpires",
			"dispatchMode": object{"type": "start_immediately"}, "backgroundAfterRun": t.id,
			"backgroundProviderThread": t.run["providerThreadId"]})
	})
}

func (t *turn) observeClaudeCache(usage object) {
	if usage == nil {
		return
	}
	cached := asObject(usage["cache_creation"])
	ttl := time.Duration(0)
	if queueNumber(cached, "ephemeral_5m_input_tokens") > 0 {
		ttl = 5 * time.Minute
	} else if queueNumber(cached, "ephemeral_1h_input_tokens") > 0 {
		ttl = time.Hour
	}
	observedAt := time.Now()
	switch {
	case ttl > 0:
		t.cacheExpires = observedAt.Add(ttl)
	case queueNumber(usage, "cache_creation_input_tokens") > 0 ||
		queueNumber(usage, "cache_read_input_tokens") == 0 || !observedAt.Before(t.cacheExpires):
		t.cacheExpires = time.Time{}
	}
	t.cacheInput = queueNumber(usage, "input_tokens") + queueNumber(usage, "cache_creation_input_tokens") + queueNumber(usage, "cache_read_input_tokens")
}

func backgroundTurnReady(tx *sql.Tx, thread, previous string, cmd object) (bool, error) {
	var ready bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_threads t
		JOIN orchestration_v2_projection_runs r ON r.thread_id=t.thread_id AND r.run_id=?
		JOIN orchestration_v2_projection_messages m ON m.message_id=json_extract(r.payload_json,'$.userMessageId')
		WHERE t.thread_id=? AND t.deleted_at IS NULL AND t.archived_at IS NULL
		AND json_extract(t.payload_json,'$.settledAt') IS NULL AND coalesce(json_extract(t.payload_json,'$.settledOverride'),'')!='settled'
		AND coalesce(json_extract(t.payload_json,'$.snoozedUntil'),'')<=?
		AND coalesce(json_extract(t.payload_json,'$.lineage.relationshipToParent'),'')!='subagent'
		AND r.status=? AND r.provider_instance_id=t.provider_instance_id AND lower(trim(json_extract(m.payload_json,'$.text'))) NOT LIKE '/%'
		AND (? IS NULL OR r.provider_thread_id=? AND t.active_provider_thread_id=?)
		AND NOT EXISTS (SELECT 1 FROM orchestration_v2_projection_runs later WHERE later.thread_id=t.thread_id AND
			later.ordinal>r.ordinal AND (later.status!='cancelled' OR json_extract(later.payload_json,'$.startedAt') IS NOT NULL))
		AND NOT EXISTS (SELECT 1 FROM orchestration_v2_projection_runtime_requests q WHERE q.thread_id=t.thread_id AND q.status='pending')
		AND NOT EXISTS (SELECT 1 FROM orchestration_v2_projection_turn_items i WHERE i.thread_id=t.thread_id
			AND i.status IN ('pending','running','waiting') AND i.type IN ('subagent','command_execution','dynamic_tool'))
		)`, previous, thread, now(), cmp.Or(rawString(cmd, "backgroundRunStatus"), "completed"),
		cmd["backgroundProviderThread"], cmd["backgroundProviderThread"], cmd["backgroundProviderThread"]).Scan(&ready)
	return ready, err
}
