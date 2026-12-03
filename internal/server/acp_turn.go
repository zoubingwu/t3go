package server

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"t3go/internal/codex"
)

//go:embed acp_instructions.txt
var acpInstructions string

//go:embed harness_runtime_info.txt
var harnessRuntimeTemplate string

func harnessRuntimeInfo(name, model, effort string) string {
	label := name + " harness"
	model = strings.Join(strings.Fields(model), " ")
	if model != "" && model != "auto" && model != "default" {
		label += ", as " + model
	}
	if effort = strings.Join(strings.Fields(effort), " "); effort != "" {
		label += " with " + effort + " reasoning effort"
	}
	return strings.TrimSpace(strings.Replace(harnessRuntimeTemplate, "{{harness}}", label, 1))
}

func (t *turn) acpPrompt(prompt string) ([]object, error) {
	text := outputPrompt(prompt, t.run["outputSchema"])
	blocks, err := t.s.attachmentInput("acp", text, t.attachments)
	if err != nil {
		return nil, err
	}
	if len(blocks) > 0 && blocks[0]["type"] == "text" {
		user := rawString(blocks[0], "text")
		if !strings.HasPrefix(strings.TrimSpace(user), "/") {
			mode := "Default\n\nPrefer making reasonable assumptions and carrying out the user's request. Ask a concise question only when a missing user decision would materially change the result. Treat this mode as active until T3 Code supplies a different interaction-mode instruction."
			if t.thread["interactionMode"] == "plan" {
				mode = "Plan\n\nInvestigate with read-only actions and do not edit files or otherwise execute the implementation. Resolve discoverable facts before asking questions. When the requirements are decision complete, return a concrete implementation plan and do not start implementing it. Treat this mode as active until T3 Code supplies a different interaction-mode instruction."
			}
			blocks[0]["text"] = "<t3_code_instructions>\n## T3 Code interaction mode: " + mode + "\n\n" + strings.TrimSpace(acpInstructions) + "\n</t3_code_instructions>\n\n<user_request>\n" + user + "\n</user_request>"
		}
	}
	if t.driver == "kiro" {
		blocks = append(blocks, object{"type": "text", "text": harnessRuntimeInfo("Kiro", "", "")})
	}
	return blocks, nil
}

func usesACP(driver string) bool {
	switch driver {
	case "kiro", "fx", "grok", "antigravity", "acpRegistry":
		return true
	}
	return false
}

func (s *Server) acpCommand(ctx context.Context, driver string, entry object, instance, cwd, mode string) (*exec.Cmd, error) {
	switch driver {
	case "kiro":
		return s.kiroCommand(ctx, entry, cwd, "acp", "--agent-engine=v3", "--auth-method=cli")
	case "fx":
		return s.nativeProviderCommand(ctx, entry, cwd, "fx", "acp")
	case "antigravity":
		return s.antigravityCommand(ctx, instance, entry, cwd)
	case "grok":
		return s.nativeProviderCommand(ctx, entry, cwd, "grok", grokLaunchArgs(mode)...)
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
	if driver == "grok" {
		params["_meta"] = object{"clientType": "extension"}
	}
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
	cmd, err := t.s.acpCommand(processCtx, t.driver, entry, instance, t.cwd, t.s.policy.clampMode(rawString(t.thread, "runtimeMode")))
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
	token, release := t.s.threadMcpCredential(t.thread, instance)
	defer release()
	self, err := os.Executable()
	if err != nil {
		return err
	}
	native := t.native
	bridge := object{
		"name": "t3-code", "command": self, "args": []string{"acp-mcp-bridge"},
		"env": []object{
			{"name": "ELECTRON_RUN_AS_NODE", "value": "1"},
			{"name": "T3_ACP_MCP_ENDPOINT", "value": t.s.mcpEndpoint},
			{"name": "T3_ACP_MCP_AUTHORIZATION", "value": "Bearer " + token},
		},
	}
	args := object{"cwd": t.cwd, "mcpServers": []object{bridge}}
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
	session, err := acpOpenSession(cli, method, args, init, acpAuthMethod(t.driver, entry, cmd.Env))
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
	if t.driver == "antigravity" {
		t.s.rememberAntigravityModels(instance, antigravityAuth(asObject(entry["config"])), session)
	}
	if err = t.configureACP(cli, native, session, init); err != nil {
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
		if t.driver == "grok" {
			params["_meta"] = object{"cancelTrigger": "ctrl_c"}
		}
		return cli.Notify("session/cancel", params)
	}
	t.s.mu.Unlock()
	started()
	tools := make(map[string]object)
	cli.Event = func(f codex.Frame) error { return t.acpFrame(processCtx, cli, native, tools, f) }
	text, delivery, err := t.promptWithHistory(nil, native, input)
	if err != nil {
		return err
	}
	prompt, err := t.acpPrompt(text)
	if err != nil {
		return err
	}
	params := object{"sessionId": native, "prompt": prompt}
	var result object
	if t.driver == "grok" {
		result, err = grokPrompt(cli, params, rawString(t.run, "id"))
	} else {
		result, err = cli.Call("session/prompt", params)
	}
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
