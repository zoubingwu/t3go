package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"t3go/internal/codex"
)

func usesACP(driver string) bool {
	switch driver {
	case "kiro", "fx", "antigravity", "acpRegistry":
		return true
	}
	return false
}

func (s *Server) acpCommand(ctx context.Context, driver string, entry object, instance, cwd string) (*exec.Cmd, error) {
	switch driver {
	case "kiro":
		return s.kiroCommand(ctx, entry, cwd, "acp", "--agent-engine=v3", "--auth-method=cli")
	case "fx":
		return s.nativeProviderCommand(ctx, entry, cwd, "fx", "acp")
	case "antigravity":
		return s.antigravityCommand(ctx, instance, entry, cwd)
	case "acpRegistry":
		cfg := asObject(entry["config"])
		command := strings.TrimSpace(rawString(cfg, "commandPath"))
		if cfg["source"] != "local" {
			return s.registryCommand(ctx, entry, cwd)
		}
		if command == "" {
			return nil, errors.New("select a local ACP command in provider settings")
		}
		var args []string
		for _, v := range arrayField(cfg, "commandArgs") {
			arg, ok := v.(string)
			if !ok {
				return nil, errors.New("ACP command arguments must be strings")
			}
			args = append(args, arg)
		}
		return s.nativeProviderCommand(ctx, entry, cwd, command, args...)
	}
	return nil, fmt.Errorf("unknown ACP driver %q", driver)
}

func acpInitialize(cli *codex.Client, driver string) (object, error) {
	caps := object{
		"fs": object{"readTextFile": false, "writeTextFile": false}, "terminal": false,
		"session": object{"notices": object{}, "compaction": object{}},
	}
	if driver == "kiro" {
		caps["_meta"] = object{"kiro": object{"hooks": object{"enabled": true, "v2": true}}}
		caps["elicitation"] = object{"form": object{}}
	}
	params := object{"protocolVersion": 2, "clientInfo": object{"name": "t3-code", "version": "0.0.0"}, "clientCapabilities": caps}
	return cli.Call("initialize", params)
}

func (t *turn) executeACP(ctx context.Context, input string, started func()) error {
	settings, err := t.s.runtimeSettings()
	if err != nil {
		return err
	}
	if err = t.s.exportReaders.QueryRowContext(ctx, "SELECT provider_session_id FROM orchestration_v2_projection_provider_threads WHERE provider_thread_id=?", t.run["providerThreadId"]).Scan(&t.providerSessionID); err != nil {
		return err
	}
	instance := rawString(t.selection, "instanceId")
	entry := asObject(asObject(settings["providerInstances"])[instance])
	processCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd, err := t.s.acpCommand(processCtx, t.driver, entry, instance, t.cwd)
	if err != nil {
		return err
	}
	if t.driver == "antigravity" {
		cleanup, err := antigravityTemp(cmd)
		if err != nil {
			return err
		}
		defer cleanup()
	}
	cli, err := codex.StartStdio(cmd, true)
	if err != nil {
		return err
	}
	defer cli.Close()
	timer := time.AfterFunc(5*time.Minute, cancel)
	defer timer.Stop()
	init, err := acpInitialize(cli, t.driver)
	if err != nil {
		return err
	}
	threadID := rawString(t.thread, "id")
	browser, device := t.s.threadToolCapabilities(t.thread)
	token, release := t.s.mcpThreads.acquire(threadID, instance, browser, device)
	defer release()
	self, err := os.Executable()
	if err != nil {
		return err
	}
	native := t.native
	instructions := acpInstructionState{native: native, providerSession: t.providerSessionID}
	if cached, ok := t.s.acpInstructions.LoadAndDelete(threadID); ok && native != "" {
		previous := cached.(acpInstructionState)
		if previous.native == native && previous.providerSession == t.providerSessionID {
			instructions = previous
		}
	}
	cli.Event = func(f codex.Frame) error {
		instructions.observeCompaction(f)
		if len(f.ID) > 0 {
			return cli.Reject(f)
		}
		return nil
	}
	bridge := object{
		"name": "t3-code", "command": self, "args": []string{"acp-mcp-bridge"},
		"env": []object{
			{"name": "ELECTRON_RUN_AS_NODE", "value": "1"},
			{"name": "T3_ACP_MCP_ENDPOINT", "value": t.s.mcpEndpoint},
			{"name": "T3_ACP_MCP_AUTHORIZATION", "value": "Bearer " + token},
		},
	}
	servers, _, err := t.s.sessionTools(t.thread, "acp", token)
	if err != nil {
		return err
	}
	entries := []object{bridge}
	httpMcp := asObject(asObject(init["agentCapabilities"])["mcpCapabilities"])["http"] == true
	for _, name := range slices.Sorted(maps.Keys(servers)) {
		entry := asObject(servers[name])
		entry["name"] = name
		field := "env"
		if entry["type"] == "http" {
			if !httpMcp {
				continue
			}
			field = "headers"
			delete(entry, "oauth")
		} else {
			delete(entry, "type")
		}
		vars := asObject(entry[field])
		rows := []object{}
		for _, key := range slices.Sorted(maps.Keys(vars)) {
			rows = append(rows, object{"name": key, "value": vars[key]})
		}
		entry[field] = rows
		entries = append(entries, entry)
	}
	args := object{"cwd": t.cwd, "mcpServers": entries}
	method, stage := "session/new", sessionAttach
	if native != "" {
		method, stage = "session/load", sessionResume
		args["sessionId"] = native
		agent := asObject(init["agentCapabilities"])
		if t.driver == "antigravity" || agent["loadSession"] != true && asObject(agent["sessionCapabilities"])["resume"] != nil {
			method = "session/resume"
		}
	}
	if err = t.publishProviderSession(stage); err != nil {
		return err
	}
	if t.driver == "antigravity" {
		if _, err := cli.Call("authenticate", object{"methodId": antigravityAuth(asObject(entry["config"]))}); err != nil {
			return err
		}
	}
	session, err := acpOpenSession(cli, method, args, init, rawString(asObject(entry["config"]), "authMethodId"))
	if err != nil {
		return err
	}
	if native != "" {
		if err = t.publishProviderSession(sessionResumed); err != nil {
			return err
		}
	} else {
		native = rawString(session, "sessionId")
	}
	if native == "" {
		return fmt.Errorf("%s returned an empty session ID", t.driver)
	}
	instructions.native = native
	if t.driver == "antigravity" {
		t.s.rememberAntigravityModels(instance, antigravityAuth(asObject(entry["config"])), session)
	}
	if err = t.configureACP(cli, native, session); err != nil {
		return err
	}
	if err = t.bindNative(native, false); err != nil {
		return err
	}
	if err = t.acceptProviderTurn(object{"id": native}); err != nil {
		return err
	}
	timer.Stop()
	t.s.mu.Lock()
	t.interrupt = func() error {
		time.AfterFunc(3*time.Second, cancel)
		params := object{"sessionId": native}
		return cli.Notify("session/cancel", params)
	}
	t.s.mu.Unlock()
	started()
	tools := make(map[string]object)
	cli.Event = func(f codex.Frame) error {
		instructions.observeCompaction(f)
		return t.acpFrame(processCtx, cli, native, tools, f)
	}
	text, delivery, err := t.promptWithHistory(nil, native, input)
	if err != nil {
		return err
	}
	prompt, err := t.acpPrompt(text, &instructions, browser)
	if err != nil {
		return err
	}
	params := object{"sessionId": native, "prompt": prompt}
	result, err := cli.Call("session/prompt", params)
	select {
	case <-t.stopRequested:
		return errTurnInterrupted
	default:
	}
	if err != nil {
		return err
	}
	if delivery != nil {
		if err := t.saveHandoffDelivery(delivery, native, "inline"); err != nil {
			return err
		}
	}
	switch result["stopReason"] {
	case "end_turn", "max_tokens", "max_turn_requests":
		t.s.acpInstructions.Store(threadID, instructions)
		return nil
	case "cancelled":
		return errTurnInterrupted
	}
	return fmt.Errorf("%s stopped the turn: %v", t.driver, result["stopReason"])
}

func (t *turn) acpFrame(ctx context.Context, cli *codex.Client, native string, tools map[string]object, f codex.Frame) error {
	turnID := rawString(asObject(t.providerTurn["nativeTurnRef"]), "nativeId")

	if len(f.ID) > 0 {
		if f.Method == "session/request_permission" {
			if f.Params["sessionId"] != native {
				return cli.Reply(f, object{"outcome": object{"outcome": "cancelled"}})
			}
			return t.acpApproval(ctx, cli, f, tools)
		}
		return cli.Reject(f)
	}
	if f.Method != "session/update" || f.Params["sessionId"] != native {
		return nil
	}
	update := asObject(f.Params["update"])
	if update["sessionUpdate"] == "tool_call" || update["sessionUpdate"] == "tool_call_update" {
		return t.acpTool(native, tools, update)
	}
	if update["sessionUpdate"] != "agent_message_chunk" {
		return nil
	}
	content := asObject(update["content"])
	if content["type"] != "text" {
		return nil
	}
	id := turnID + ":assistant:0"
	if msg := rawString(update, "messageId"); msg != "" {
		id = turnID + ":assistant:message:" + msg
	}
	return t.appendReplyText(t.providerReply(id), rawString(content, "text"))
}
