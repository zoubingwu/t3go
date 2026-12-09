package server

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

func (t *turn) claudeProcess(ctx context.Context, instance object, sessionArgs []string, privateDir, native string) (*exec.Cmd, error) {
	cfg := asObject(instance["config"])
	env, _, err := claudeEnvironment(t.cwd, cfg, instance)
	if err != nil {
		return nil, err
	}
	binary := expandHome(cmp.Or(str(cfg, "binaryPath"), "claude"))
	if runtime.GOOS != "windows" {
		var found bool
		if binary, found = terminalShellPath(binary, t.s.Cwd, env["PATH"]); !found {
			return nil, errors.New("Claude CLI (`claude`) is required but not available on PATH.")
		}
	}
	mode := map[string]string{"approval-required": "default", "auto": "auto", "auto-accept-edits": "acceptEdits", "full-access": "bypassPermissions"}[rawString(t.thread, "runtimeMode")]
	if t.thread["interactionMode"] == "plan" {
		mode = "plan"
	}
	modelSettings, err := claudeLaunchSettings(cfg, t.cwd)
	if err != nil {
		return nil, err
	}
	if modelSettings == nil {
		modelSettings = object{}
	}
	_, disabled, err := t.s.sessionTools(t.thread, "claude", "")
	if err != nil {
		return nil, err
	}
	if len(disabled) > 0 {
		flags := asObject(modelSettings["skillOverrides"])
		if flags == nil {
			flags = object{}
		}
		for _, name := range disabled {
			flags[name] = "off"
		}
		modelSettings["skillOverrides"] = flags
	}
	model, effort := t.s.claudeGuideModelOptions(t.selection, cfg, modelSettings)
	args := []string{"-p", "--verbose", "--input-format", "stream-json", "--output-format", "stream-json", "--include-partial-messages", "--permission-prompt-tool", "stdio", "--permission-mode", cmp.Or(mode, "default"), "--model", model}
	if effort != "" {
		args = append(args, "--effort", effort)
	}
	if len(modelSettings) > 0 {
		path := filepath.Join(privateDir, "settings.json")
		if err := os.WriteFile(path, []byte(jsonValue(modelSettings)), 0600); err != nil {
			return nil, err
		}
		args = append(args, "--settings", path)
	}
	if fork := t.fork; fork != nil {
		home := resolveFrom(t.cwd, cmp.Or(env["CLAUDE_CONFIG_DIR"], filepath.Join(cmp.Or(env["HOME"], expandHome("~")), ".claude")))
		path, head, err := forkClaudeTranscript(ctx, home, fork.threadID, fork.turnID, native)
		if err != nil {
			return nil, err
		}
		fork.transcript = path
		fork.metadata["forkHeadMessageId"] = head
	}
	args = append(args, sessionArgs...)
	delete(env, "T3CODE_THREAD_MCP_TOKEN")
	env["T3CODE_THREAD_ID"] = rawString(t.thread, "id")
	env["CLAUDE_CODE_ENABLE_TELEMETRY"] = "0"
	if t.promptSuggestions() {
		env["CLAUDE_CODE_ENABLE_PROMPT_SUGGESTION"] = "1"
	}
	cmd := exec.CommandContext(ctx, binary, args...)
	isolateWorktreeProcess(cmd)
	cmd.Dir, cmd.Env = t.cwd, processEntries(env)
	return cmd, cmd.Err
}

func (t *turn) claudeInstructions(config object) (string, error) {
	parts := []string{t.runtimeInstructions("Claude Code", "", ""), orchestrationInstructions}
	launch := rawString(config, "launchArgs")
	if file, specified := claudeLaunchArg(launch, "append-system-prompt-file"); specified {
		if file == "" {
			return "", errors.New("Claude's --append-system-prompt-file requires a file path.")
		}
		path := resolveFrom(t.cwd, expandHome(file))
		content, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("Claude could not read the --append-system-prompt-file at %s: %w", path, err)
		}
		text := strings.TrimSuffix(strings.TrimSuffix(string(content), "\n"), "\r")
		if text != "" {
			parts = append(parts, text)
		}
	}
	if inline, _ := claudeLaunchArg(launch, "append-system-prompt"); inline != "" {
		parts = append(parts, inline)
	}
	return strings.Join(parts, "\n\n"), nil
}

// Register thread tools over the CLI control channel before delivering user input.
func claudeSetupRequest(lines *bufio.Scanner, send func(object) error, cancel context.CancelFunc, request object, timeout time.Duration) error {
	id := uuid.NewString()
	timer := time.AfterFunc(timeout, cancel)
	defer timer.Stop()
	if err := send(object{"type": "control_request", "request_id": id, "request": request}); err != nil {
		return err
	}
	for lines.Scan() {
		var frame object
		if err := json.Unmarshal(lines.Bytes(), &frame); err != nil {
			return err
		}
		response := asObject(frame["response"])
		if frame["type"] != "control_response" || response["request_id"] != id {
			continue
		}
		if response["subtype"] != "success" {
			return fmt.Errorf("Claude rejected %s", request["subtype"])
		}
		return nil
	}
	if err := lines.Err(); err != nil {
		return err
	}
	return fmt.Errorf("Claude exited while waiting for %s", request["subtype"])
}

func (t *turn) claudePrompt(text string) (any, error) {
	text = outputPrompt(text, t.run["outputSchema"])
	if len(t.attachments) == 0 {
		return text, nil
	}
	return t.s.attachmentInput("claudeAgent", text, t.attachments)
}

func (t *turn) executeClaude(ctx context.Context, input string, started func()) error {
	settings, err := t.s.runtimeSettings()
	if err != nil {
		return err
	}
	instance := asObject(asObject(settings["providerInstances"])[rawString(t.selection, "instanceId")])
	instructions, err := t.claudeInstructions(asObject(instance["config"]))
	if err != nil {
		return &turnStartFailure{err, "provider-session-open-failure", "Provider session failed to open"}
	}
	var cursor string
	var hasHistory bool
	if err := t.s.exportReaders.QueryRowContext(ctx, `SELECT provider_session_id,
 coalesce(json_extract(p.payload_json,'$.nativeConversationHeadRef.nativeId'),''),
 json_extract(p.payload_json,'$.forkedFrom') IS NOT NULL OR EXISTS (
 SELECT 1 FROM orchestration_v2_projection_provider_turns WHERE provider_thread_id=p.provider_thread_id) OR EXISTS (
 SELECT 1 FROM provider_session_runtime r WHERE r.thread_id=p.thread_id
 AND json_extract(r.resume_cursor_json,'$.resume')=json_extract(p.payload_json,'$.nativeThreadRef.nativeId'))
 FROM orchestration_v2_projection_provider_threads p WHERE p.provider_thread_id=?`, t.run["providerThreadId"]).Scan(&t.providerSessionID, &cursor, &hasHistory); err != nil {
		return err
	}
	native := t.native
	if t.fork != nil || native == "" {
		native = uuid.NewString()
	}
	token, release := t.s.threadMcpCredential(t.thread, rawString(t.selection, "instanceId"))
	defer release()
	processCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	dir, err := os.MkdirTemp("", "t3go-claude-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	sessionArgs := []string{"--session-id", native}
	if t.fork != nil {
		sessionArgs = []string{"--resume", native}
	} else if t.native != "" && (hasHistory || cursor != "") {
		sessionArgs = []string{"--resume", native}
		if cursor != "" {
			sessionArgs = append(sessionArgs, "--resume-session-at", cursor)
		}
	}
	if fork := t.fork; fork != nil {
		defer func() {
			if t.fork != nil && fork.transcript != "" {
				_ = os.Remove(fork.transcript)
			}
		}()
	}
	leaveInstall, err := t.s.maintenance.enter(ctx, rawString(t.selection, "instanceId"), 1)
	if err != nil {
		return err
	}
	leaveInstall = sync.OnceFunc(leaveInstall)
	defer leaveInstall()
	cmd, err := t.claudeProcess(processCtx, instance, sessionArgs, dir, native)
	if err != nil {
		return &turnStartFailure{err, "provider-session-open-failure", "Provider session failed to open"}
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		return &turnStartFailure{err, "provider-session-open-failure", "Provider session failed to open"}
	}
	leaveInstall()
	defer func() { cancel(); _ = cmd.Wait() }()
	if err = t.publishProviderSession(sessionAttach); err != nil {
		return err
	}
	wire := json.NewEncoder(in)
	var writeMu sync.Mutex
	send := func(frame object) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return wire.Encode(frame)
	}
	lines := bufio.NewScanner(out)
	lines.Buffer(make([]byte, 65536), 32<<20)
	servers, _, err := t.s.sessionTools(t.thread, "claude", token)
	if err != nil {
		return err
	}
	servers["t3-code"] = object{"type": "http", "url": t.s.mcpEndpoint, "headers": object{"Authorization": "Bearer " + token}, "timeout": (65 * time.Minute).Milliseconds()}
	if err = claudeSetupRequest(lines, send, cancel, object{"subtype": "initialize", "appendSystemPrompt": instructions}, 5*time.Minute); err != nil {
		return &turnStartFailure{err, "provider-session-open-failure", "Provider session failed to open"}
	}
	if err = claudeSetupRequest(lines, send, cancel, object{"subtype": "mcp_set_servers", "servers": servers}, 90*time.Second); err != nil {
		return &turnStartFailure{err, "provider-session-open-failure", "Provider session failed to open"}
	}
	prompt, delivery, err := t.promptWithHistory(nil, native, input)
	if err != nil {
		return err
	}
	content, err := t.claudePrompt(prompt)
	if err != nil {
		return err
	}
	if err = send(object{"type": "user", "session_id": native, "uuid": uuid.NewString(), "message": object{"role": "user", "content": content}, "parent_tool_use_id": nil}); err != nil {
		return err
	}
	stream := claudeTextStream{turn: t, tools: make(map[string]object)}
	for lines.Scan() {
		var f object
		if err = json.Unmarshal(lines.Bytes(), &f); err != nil {
			return fmt.Errorf("Claude stream: %w", err)
		}
		control := f["type"] == "control_request"
		if !control && f["session_id"] == native && f["parent_tool_use_id"] != nil {
			stream.hasSubagents = true
			continue
		}
		if f["session_id"] != native && !control {
			continue
		}
		if t.providerTurn == nil {
			if err = t.bindNative(native, false); err != nil {
				return err
			}
			t.fork = nil
			if delivery != nil {
				if err = t.saveHandoffDelivery(delivery, native, "inline"); err != nil {
					return err
				}
			}
			if err = t.acceptProviderTurn(object{"id": "turn:" + rawString(t.run, "activeAttemptId")}); err != nil {
				return err
			}
			t.s.mu.Lock()
			t.interrupt = func() error {
				// Give the CLI time to stop its tools and flush the native session.
				time.AfterFunc(3*time.Second, cancel)
				return send(object{"type": "control_request", "request_id": uuid.NewString(), "request": object{"subtype": "interrupt"}})
			}
			t.s.mu.Unlock()
			started()
		}
		if control {
			req := asObject(f["request"])
			if req["subtype"] == "can_use_tool" {
				if err = stream.startTool(rawString(req, "tool_use_id"), rawString(req, "tool_name"), asObject(req["input"])); err != nil {
					return err
				}
			}
			if err = t.claudeControl(ctx, send, f); err != nil {
				return err
			}
			continue
		}
		if f["type"] == "result" {
			var terminalErr error
			select {
			case <-t.stopRequested:
				terminalErr = errTurnInterrupted
			default:
				terminalErr = stream.result(f)
			}
			// Closing the input lets the CLI persist the session before the next resume.
			_ = in.Close()
			timer := time.AfterFunc(3*time.Second, cancel)
			for lines.Scan() {
				var trailing object
				if terminalErr == nil && json.Unmarshal(lines.Bytes(), &trailing) == nil && trailing["type"] == "prompt_suggestion" && trailing["session_id"] == native {
					_ = stream.consume(trailing)
				}
			}
			timer.Stop()
			if terminalErr != nil {
				return terminalErr
			}
			return ctx.Err()
		}
		if err = stream.consume(f); err != nil {
			return err
		}
	}
	select {
	case <-t.stopRequested:
		return errTurnInterrupted
	default:
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err = lines.Err(); err != nil {
		return err
	}
	return errors.New("Claude exited before completing the turn")
}
