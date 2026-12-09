package server

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

func (s openCodeServer) send(ctx context.Context, method, path string, body object, out any) error {
	var r io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(payload)
	}
	resp, err := s.request(ctx, method, path, r)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	_, err = io.Copy(io.Discard, resp.Body)
	return err
}

func (t *turn) openCodePermissions(tools openCodeTools) []object {
	rule := func(action, effect string) object { return object{"action": action, "effect": effect, "resource": "*"} }
	mode := t.s.policy.clampMode(rawString(t.thread, "runtimeMode"))
	rules := []object{rule("*", "allow")}
	if mode != "full-access" {
		edit := "ask"
		if mode == "auto-accept-edits" {
			edit = "allow"
		}
		rules = []object{rule("shell", "ask"), rule("edit", edit), rule("external_directory", "ask")}
	}
	if t.thread["interactionMode"] == "plan" {
		rules = append(rules, rule("edit", "deny"))
	}
	rules = append(rules, rule("t3-code-*", "deny"))
	if tools.builtIn != "" {
		rules = append(rules, rule(tools.builtIn+"_*", "allow"), rule("t3u-*", "deny"))
	}
	for _, name := range tools.servers {
		rules = append(rules, rule(name+"_*", "allow"))
	}
	for _, name := range tools.disabledSkills {
		rules = append(rules, object{"action": "skill", "resource": name, "effect": "deny"})
	}
	return rules
}

func (t *turn) openCodeSession(ctx context.Context, client openCodeServer, tools openCodeTools) (string, error) {
	provider, model, ok := strings.Cut(rawString(t.selection, "model"), "/")
	if !ok || provider == "" || model == "" {
		return "", errors.New("OpenCode model must use provider/model format")
	}
	ref := object{"id": model, "providerID": provider}
	if variant, ok := modelOption(t.selection, "variant").(string); ok && variant != "" && variant != "t3:default" {
		ref["variant"] = variant
	}
	agent := "build"
	if t.thread["interactionMode"] == "plan" {
		agent = "plan"
	}
	permissions := t.openCodePermissions(tools)
	if t.native == "" {
		if err := t.publishProviderSession(sessionAttach); err != nil {
			return "", err
		}
		body := object{"location": object{"directory": t.cwd}, "agent": agent, "model": ref, "permissions": permissions}
		if title := rawString(t.thread, "title"); title != "" {
			body["title"] = title
		}
		var created struct{ Data struct{ ID string } }
		if err := client.send(ctx, http.MethodPost, "/api/session", body, &created); err != nil {
			return "", err
		}
		if created.Data.ID == "" {
			return "", errors.New("OpenCode returned an empty session ID")
		}
		return created.Data.ID, nil
	}
	if err := t.publishProviderSession(sessionResume); err != nil {
		return "", err
	}
	path := "/api/session/" + url.PathEscape(t.native)
	if err := client.send(ctx, http.MethodPatch, path, object{"permissions": permissions}, nil); err != nil {
		return "", err
	}
	if err := client.send(ctx, http.MethodPost, path+"/model", object{"model": ref}, nil); err != nil {
		return "", err
	}
	if err := client.send(ctx, http.MethodPost, path+"/agent", object{"agent": agent}, nil); err != nil {
		return "", err
	}
	return t.native, t.publishProviderSession(sessionResumed)
}

func (t *turn) executeOpenCode(ctx context.Context, input string, started func()) error {
	settings, err := t.s.runtimeSettings()
	if err != nil {
		return err
	}
	instance := rawString(t.selection, "instanceId")
	entry := asObject(asObject(settings["providerInstances"])[instance])
	poolKey := instance
	token := ""
	if rawString(asObject(entry["config"]), "serverUrl") == "" {
		var closeToken func()
		token, closeToken = t.s.threadMcpCredential(t.thread, instance)
		defer closeToken()
	}
	configs, disabled, err := t.s.sessionTools(t.thread, "opencode", token)
	if err != nil {
		return err
	}
	if token != "" { // OpenCode 1 registers MCP servers by directory and has no per-thread namespace.
		poolKey += "\x00" + rawString(t.thread, "id") + "\x00" + jsJSON(configs)
	}
	client, release, err := t.s.openCodeConnection(ctx, poolKey, entry)
	if err != nil {
		return err
	}
	defer release()
	err = t.s.exportReaders.QueryRowContext(ctx, "SELECT coalesce(provider_session_id,?) FROM orchestration_v2_projection_provider_threads WHERE provider_thread_id=? AND provider_instance_id=?", codexSessionID(instance), t.run["providerThreadId"], instance).Scan(&t.providerSessionID)
	if err != nil {
		return err
	}
	setup, cancelSetup := context.WithTimeout(ctx, 30*time.Second)
	defer cancelSetup()
	if client.legacy {
		client.directory = t.cwd
	}
	tools, cleanMcp := t.openCodeMcp(setup, client, token, configs, disabled)
	defer cleanMcp()
	if client.legacy && client.local && tools.builtIn == "" {
		return errors.New("could not register the thread MCP server with OpenCode")
	}
	var native string
	if client.legacy {
		native, err = t.legacyOpenCodeSession(setup, client, tools)
	} else {
		native, err = t.openCodeSession(setup, client, tools)
	}
	if err != nil {
		return err
	}
	if !client.legacy {
		path := "/api/experimental/session/" + url.PathEscape(native) + "/instructions/entries/t3-code"
		err = client.send(setup, http.MethodPut, path, object{"value": t.openCodeInstructions(tools.builtIn != "")}, nil)
		// Older OpenCode 2 servers still accept prompts without an instruction entry.
		if err != nil && !errors.Is(err, openCodeHTTPError(http.StatusNotFound)) {
			return err
		}
	}
	if err = t.bindNative(native, false); err != nil {
		return err
	}
	text, delivery, err := t.promptWithHistory(nil, native, input)
	if err != nil {
		return err
	}
	streamCtx, closeStream := context.WithCancel(ctx)
	defer closeStream()
	// Subscribe before submitting the prompt. Short replies can finish before the POST returns.
	timer := time.AfterFunc(10*time.Second, closeStream)
	events, base, submit, abort := "/api/event", "/api/session/", "/prompt", "/interrupt"
	if client.legacy {
		events, base, submit, abort = "/event", "/session/", "/prompt_async", "/abort"
	}
	stream, err := client.request(streamCtx, http.MethodGet, events, nil)
	timer.Stop()
	if err != nil {
		return err
	}
	defer stream.Body.Close()
	path := base + url.PathEscape(native)
	id := "msg_t3_turn_" + native + ":" + rawString(t.run, "activeAttemptId")
	var body object
	if client.legacy {
		id, body, err = t.legacyOpenCodePrompt(text, client.local)
	} else {
		body, err = t.openCodePrompt(text, client.local)
		if err == nil {
			body["id"] = id
		}
	}
	if err != nil {
		return err
	}
	interrupt := func() error {
		stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return client.send(stop, http.MethodPost, path+abort, nil, nil)
	}
	if err = client.send(setup, http.MethodPost, path+submit, body, nil); err != nil {
		return err
	}
	finished := false
	defer func() {
		if !finished {
			_ = interrupt()
		}
	}()
	if err = t.acceptProviderTurn(object{"id": id}); err != nil {
		return err
	}
	if delivery != nil {
		if err = t.saveHandoffDelivery(delivery, native, "inline"); err != nil {
			return err
		}
	}
	t.s.mu.Lock()
	t.interrupt = func() error {
		err := interrupt()
		closeStream()
		return err
	}
	t.s.mu.Unlock()
	started()
	run := openCodeTurn{turn: t, client: client, session: native, path: path, tools: map[string]object{}, promptID: id, speakers: map[string]string{}, textParts: map[string]bool{}}
	defer func() {
		for _, id := range run.questions {
			t.s.questions.Delete(id)
		}
	}()
	finished, err = run.read(streamCtx, stream.Body)
	select {
	case <-t.stopRequested:
		return errTurnInterrupted
	default:
		return err
	}
}

type openCodeTurn struct {
	*turn
	client        openCodeServer
	session, path string
	tools         map[string]object
	promptID      string
	speakers      map[string]string
	textParts     map[string]bool
	admitted      bool
	questions     []string
}

func (r *openCodeTurn) read(ctx context.Context, input io.Reader) (bool, error) {
	scan := bufio.NewScanner(input)
	scan.Buffer(make([]byte, 32<<10), 16<<20)
	var data bytes.Buffer
	for scan.Scan() {
		line := scan.Text()
		if value, ok := strings.CutPrefix(line, "data:"); ok {
			data.WriteString(strings.TrimPrefix(value, " "))
			data.WriteByte('\n')
		}
		if line != "" || data.Len() == 0 {
			continue
		}
		var ev struct {
			Type       string
			Data       object
			Properties object
		}
		err := json.Unmarshal(data.Bytes(), &ev)
		data.Reset()
		if err != nil {
			return false, fmt.Errorf("invalid OpenCode event: %w", err)
		}
		if r.client.legacy {
			done, err := r.legacyEvent(ctx, ev.Type, ev.Properties)
			if done || err != nil {
				return done, err
			}
			continue
		}
		if ev.Data["sessionID"] != r.session {
			continue
		}
		done, err := r.event(ctx, ev.Type, ev.Data)
		if done || err != nil {
			return done, err
		}
	}
	if err := scan.Err(); err != nil {
		return false, err
	}
	return false, errors.New("OpenCode disconnected before the task completed")
}

func (r *openCodeTurn) event(ctx context.Context, kind string, d object) (bool, error) {
	switch kind {
	case "session.text.delta", "session.text.ended":
		id := fmt.Sprintf("%s:text:%v", rawString(d, "assistantMessageID"), d["ordinal"])
		reply := r.providerReply(id)
		if kind == "session.text.ended" {
			if full, ok := d["text"].(string); ok && full != reply.text {
				reply.text = full
				return false, r.flushReply(reply, false)
			}
			return false, nil
		}
		return false, r.appendReplyText(reply, rawString(d, "delta"))
	case "permission.asked":
		return false, r.approval(ctx, d)
	case "session.tool.input.started", "session.tool.called", "session.tool.success", "session.tool.failed":
		return false, r.tool(kind, d)
	case "session.execution.succeeded":
		return true, nil
	case "session.execution.interrupted":
		return true, errTurnInterrupted
	case "session.execution.failed":
		return true, errors.New(cmp.Or(rawString(asObject(d["error"]), "message"), "OpenCode task failed"))
	}
	return false, nil
}

func (r *openCodeTurn) approval(ctx context.Context, d object) error {
	id, action := rawString(d, "id"), rawString(d, "action")
	if id == "" {
		return errors.New("OpenCode permission request has no ID")
	}
	kind := "command"
	switch action {
	case "edit":
		kind = "file-change"
	case "read", "external_directory":
		kind = "file-read"
	}
	var resources []string
	for _, v := range arrayField(d, "resources") {
		if s, ok := v.(string); ok {
			resources = append(resources, s)
		}
	}
	prompt := cmp.Or(rawString(d, "message"), strings.TrimSpace(action+" "+strings.Join(resources, ", ")))
	req, item, node := r.providerApprovalRecords(id, "strong", kind, prompt, r.run["rootNodeId"])
	item["options"] = []object{{"decision": "accept", "label": "Allow once"}, {"decision": "decline", "label": "Deny"}, {"decision": "cancel", "label": "Cancel"}}
	if r.client.legacy {
		item["options"] = []object{{"decision": "accept", "label": "Allow once"}, {"decision": "acceptForSession", "label": "Always allow"}, {"decision": "decline", "label": "Deny"}}
	}
	return r.awaitApproval(ctx, req, item, node, func(decision, _ string) error {
		value := "reject"
		if decision == "accept" || decision == "acceptForSession" {
			value = "once"
		}
		reply, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if r.client.legacy {
			if decision == "acceptForSession" || decision == "acceptAlways" {
				value = "always"
			}
			return r.client.send(reply, http.MethodPost, "/permission/"+url.PathEscape(id)+"/reply", object{"reply": value}, nil)
		}
		return r.client.send(reply, http.MethodPost, r.path+"/permission/"+url.PathEscape(id)+"/reply", object{"decision": value}, nil)
	})
}

func (r *openCodeTurn) tool(kind string, d object) error {
	id := rawString(d, "id")
	if id == "" {
		return nil
	}
	tool := r.tools[id]
	if tool == nil {
		tool = object{}
		r.tools[id] = tool
	}
	if name := rawString(d, "name"); name != "" {
		tool["name"] = name
	}
	if input := asObject(d["input"]); input != nil {
		tool["input"] = input
	}
	name := cmp.Or(rawString(tool, "name"), "tool")
	input := asObject(tool["input"])
	details := object{"type": "dynamic_tool", "toolName": name, "input": input}
	switch name {
	case "bash", "shell":
		details = object{"type": "command_execution", "input": cmp.Or(rawString(input, "command"), name)}
	case "edit", "write", "apply_patch":
		details = object{"type": "file_change", "fileName": cmp.Or(rawString(input, "filePath"), rawString(input, "path"), name)}
	}
	status := "running"
	switch kind {
	case "session.tool.success":
		status = "completed"
	case "session.tool.failed":
		status = "failed"
	}
	key := "provider-instance:" + rawString(r.selection, "instanceId") + ":" + r.session + ":tool:" + id
	return r.projectNativeTool(key, id, status, details, "")
}
