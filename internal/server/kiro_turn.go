package server

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"t3go/internal/codex"
)

//go:embed acp_instructions.txt
var acpInstructions string

//go:embed kiro_runtime_info.txt
var kiroRuntimeInfo string

func (t *turn) kiroPrompt(prompt string) ([]object, error) {
	text := outputPrompt(prompt, t.run["outputSchema"])
	blocks, err := t.s.attachmentInput("kiro", text, t.attachments)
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
	return append(blocks, object{"type": "text", "text": strings.TrimSpace(kiroRuntimeInfo)}), nil
}

func (t *turn) executeKiro(ctx context.Context, input string, started func()) error {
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
	cmd, err := t.s.kiroCommand(processCtx, entry, t.cwd, "acp", "--agent-engine=v3", "--auth-method=cli")
	if err != nil {
		return err
	}
	cli, err := codex.StartStdio(cmd, true)
	if err != nil {
		return err
	}
	defer cli.Close()
	caps := object{
		"fs": object{"readTextFile": false, "writeTextFile": false}, "terminal": false,
		"session": object{"notices": object{}, "compaction": object{}}, "elicitation": object{"form": object{}},
		"_meta": object{"kiro": object{"hooks": object{"enabled": true, "v2": true}}},
	}
	timer := time.AfterFunc(5*time.Minute, cancel)
	defer timer.Stop()
	_, err = cli.Call("initialize", object{"protocolVersion": 2, "clientInfo": object{"name": "t3-code", "version": "0.0.0"}, "clientCapabilities": caps})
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
	}
	if err = t.publishProviderSession(stage); err != nil {
		return err
	}
	session, err := cli.Call(method, args)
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
		return errors.New("Kiro returned an empty session ID")
	}
	autopilot := "off"
	if t.kiroFullAccess() {
		autopilot = "on"
	}
	for _, option := range providerRows(session["configOptions"]) {
		if option["id"] == "autopilot" && option["currentValue"] != autopilot {
			if _, err = cli.Call("session/set_config_option", object{"sessionId": native, "configId": "autopilot", "value": autopilot}); err != nil {
				return err
			}
		}
	}
	if model := rawString(t.selection, "model"); model != "" && model != "default" {
		if _, err = cli.Call("session/set_config_option", object{"sessionId": native, "configId": "model", "value": model}); err != nil {
			return err
		}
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
		return cli.Notify("session/cancel", object{"sessionId": native})
	}
	t.s.mu.Unlock()
	started()
	tools := make(map[string]object)
	cli.Event = func(f codex.Frame) error { return t.kiroFrame(processCtx, cli, native, tools, f) }
	text, delivery, err := t.promptWithHistory(nil, native, input)
	if err != nil {
		return err
	}
	prompt, err := t.kiroPrompt(text)
	if err != nil {
		return err
	}
	result, err := cli.Call("session/prompt", object{"sessionId": native, "prompt": prompt})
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
	return fmt.Errorf("Kiro stopped the turn: %v", result["stopReason"])
}

func (t *turn) kiroFrame(ctx context.Context, cli *codex.Client, native string, tools map[string]object, f codex.Frame) error {
	turnID := rawString(asObject(t.providerTurn["nativeTurnRef"]), "nativeId")

	if len(f.ID) > 0 {
		if f.Method == "session/request_permission" {
			if f.Params["sessionId"] != native {
				return cli.Reply(f, object{"outcome": object{"outcome": "cancelled"}})
			}
			return t.kiroApproval(ctx, cli, f, tools)
		}
		return cli.Reject(f)
	}
	if f.Method != "session/update" || f.Params["sessionId"] != native {
		return nil
	}
	update := asObject(f.Params["update"])
	if update["sessionUpdate"] == "tool_call" || update["sessionUpdate"] == "tool_call_update" {
		return t.kiroTool(native, tools, update)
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
