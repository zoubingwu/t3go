package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

func (t *turn) executePi(ctx context.Context, input string, started func()) error {
	settings, err := t.s.runtimeSettings()
	if err != nil {
		return err
	}
	instance := rawString(t.selection, "instanceId")
	entry := asObject(asObject(settings["providerInstances"])[instance])
	err = t.s.exportReaders.QueryRowContext(ctx, "SELECT provider_session_id FROM orchestration_v2_projection_provider_threads WHERE provider_thread_id=?", t.run["providerThreadId"]).Scan(&t.providerSessionID)
	if err != nil {
		return err
	}
	proc, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd, err := t.s.piCommand(proc, entry, t.cwd, t.native, false)
	if err != nil {
		return err
	}
	token, release := t.s.threadMcpCredential(t.thread, instance)
	defer release()
	if err = t.s.attachPiExtension(cmd, t.s.policy.clampMode(rawString(t.thread, "runtimeMode")), token); err != nil {
		return err
	}
	p, err := startPi(cmd)
	if err != nil {
		return err
	}
	defer p.close()
	timer := time.AfterFunc(2*time.Minute, cancel)
	defer timer.Stop()
	stage := sessionAttach
	if t.native != "" {
		stage = sessionResume
	}
	if err = t.publishProviderSession(stage); err != nil {
		return err
	}
	state, err := p.request(object{"type": "get_state"})
	if err != nil {
		return err
	}
	native := rawString(state, "sessionFile")
	if native == "" {
		return errors.New("Pi get_state returned no persisted sessionFile")
	}
	if t.native != "" {
		if native != t.native {
			return errors.New("Pi opened a different session file while resuming the thread")
		}
		if err = t.publishProviderSession(sessionResumed); err != nil {
			return err
		}
	}
	commands, err := p.request(object{"type": "get_commands"})
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(providerRows(commands["commands"]), func(c object) bool { return c["name"] == "t3-service-tier" }) {
		return errors.New("Pi could not load the T3 tool approval extension")
	}
	if err = t.selectPiModel(p, state); err != nil {
		return err
	}
	if err = t.bindNative(native, false); err != nil {
		return err
	}
	text, delivery, err := t.promptWithHistory(nil, native, input)
	if err != nil {
		return err
	}
	blocks, err := t.s.attachmentInput("acp", outputPrompt(text, t.run["outputSchema"]), t.attachments)
	if err != nil {
		return err
	}
	id := rawString(t.run, "id")
	prompt := object{"type": "prompt", "id": id, "message": ""}
	var images []object
	for _, block := range blocks {
		if block["type"] == "text" {
			prompt["message"] = block["text"]
		} else {
			images = append(images, block)
		}
	}
	if len(images) > 0 {
		prompt["images"] = images
	}
	if err = p.send(prompt); err != nil {
		return err
	}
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
		time.AfterFunc(3*time.Second, cancel)
		return p.send(object{"type": "abort", "id": "abort-" + id})
	}
	t.s.mu.Unlock()
	timer.Stop()
	started()
	run := piTurn{turn: t, rpc: p, tools: map[string]object{}, approvals: map[string]bool{}}
	err = run.receive(proc, id)
	select {
	case <-t.stopRequested:
		return errTurnInterrupted
	default:
		return err
	}
}

func (t *turn) selectPiModel(p *piRPC, state object) error {
	slug := rawString(t.selection, "model")
	active := asObject(state["model"])
	if slug != "" && slug != "default" && slug != rawString(active, "provider")+"/"+rawString(active, "id") {
		provider, model, ok := strings.Cut(slug, "/")
		if !ok || provider == "" || model == "" {
			return fmt.Errorf("Pi model %q must use provider/model format", slug)
		}
		if _, err := p.request(object{"type": "set_model", "provider": provider, "modelId": model}); err != nil {
			return err
		}
	}
	if level, _ := modelOption(t.selection, "thinking").(string); level != "" {
		if _, err := p.request(object{"type": "set_thinking_level", "level": level}); err != nil {
			return err
		}
	}
	if tier, _ := modelOption(t.selection, "serviceTier").(string); tier != "" && tier != "standard" {
		if _, err := p.request(object{"type": "prompt", "message": "/t3-service-tier " + tier}); err != nil {
			return err
		}
	}
	return nil
}

type piTurn struct {
	*turn
	rpc       *piRPC
	message   int
	tools     map[string]object
	approvals map[string]bool
}

func (r *piTurn) receive(ctx context.Context, id string) error {
	var failure error
	var questions []string
	defer func() {
		for _, id := range questions {
			r.s.questions.Delete(id)
		}
	}()
	for {
		event, err := r.rpc.read()
		if err != nil {
			return err
		}
		switch event["type"] {
		case "response":
			if event["id"] != id {
				continue
			}
			if event["success"] != true {
				return errors.New(cmp.Or(rawString(event, "error"), "Pi rejected the task"))
			}
			if asObject(event["data"])["disposition"] == "handled" {
				return nil
			}
		case "message_start":
			if asObject(event["message"])["role"] == "assistant" {
				r.message++
			}
		case "message_update":
			delta := asObject(event["assistantMessageEvent"])
			if delta["type"] == "text_delta" {
				reply := r.piReply(id, delta["contentIndex"])
				if err := r.appendReplyText(reply, rawString(delta, "delta")); err != nil {
					return err
				}
			}
		case "message_end":
			msg := asObject(event["message"])
			if msg["role"] != "assistant" {
				continue
			}
			failure = nil
			if msg["stopReason"] == "error" {
				failure = errors.New(cmp.Or(rawString(msg, "errorMessage"), "Pi reported a model error."))
			}
			for i, part := range providerRows(msg["content"]) {
				if part["type"] == "text" && rawString(part, "text") != "" {
					reply := r.piReply(id, i)
					reply.text = rawString(part, "text")
					if err := r.flushReply(reply, true); err != nil {
						return err
					}
				}
			}
		case "agent_settled":
			if event["aborted"] == true {
				return errTurnInterrupted
			}
			return failure
		case "tool_execution_start", "tool_execution_update", "tool_execution_end":
			if err := r.tool(id, event); err != nil {
				return err
			}
		case "extension_ui_request":
			q, err := r.ui(ctx, event)
			if err != nil {
				return err
			}
			if q != "" {
				questions = append(questions, q)
			}
		case "extension_error":
			return errors.New(cmp.Or(rawString(event, "error"), "Pi extension failed"))
		}
	}
}

func (r *piTurn) piReply(id string, index any) *assistantReply {
	if index == nil {
		index = 0
	}
	return r.providerReply(fmt.Sprintf("%s:message:%d:%v", id, r.message, index))
}

func (r *piTurn) tool(run string, event object) error {
	id := rawString(event, "toolCallId")
	if id == "" {
		return nil
	}
	data := r.tools[id]
	name := rawString(event, "toolName")
	args := asObject(event["args"])
	if data == nil {
		switch name {
		case "bash":
			data = object{"type": "command_execution", "input": cmp.Or(rawString(args, "command"), "bash")}
		case "edit", "write":
			data = object{"type": "file_change", "title": "Changed files", "fileName": rawString(args, "path")}
		default:
			data = object{"type": "dynamic_tool", "toolName": cmp.Or(name, "Tool"), "input": args}
		}
		r.tools[id] = data
	}
	status := "running"
	if event["type"] == "tool_execution_end" {
		status = "completed"
		if event["isError"] == true {
			status = "failed"
		}
	}
	return r.projectNativeTool(run+":tool:"+id, id, status, data, "")
}

func (r *piTurn) ui(ctx context.Context, event object) (string, error) {
	id := rawString(event, "id")
	if id == "" {
		return "", nil
	}
	title := cmp.Or(rawString(event, "title"), "Pi")
	send := func(extra object) error {
		extra["type"], extra["id"] = "extension_ui_response", id
		return r.rpc.send(extra)
	}
	switch event["method"] {
	case "confirm":
		details := rawString(event, "message")
		key := fmt.Sprintf("%d:%s%s", len(title), title, details)
		if r.approvals[key] {
			return "", send(object{"confirmed": true})
		}
		kind := "command"
		if title == "Allow edit?" || title == "Allow write?" {
			kind = "file-change"
		}
		req, item, node := r.providerApprovalRecords(id, "strong", kind, strings.TrimSpace(title+"\n"+details), r.run["rootNodeId"])
		return "", r.awaitApproval(ctx, req, item, node, func(decision, _ string) error {
			if decision == "acceptForSession" {
				r.approvals[key] = true
			}
			return send(object{"confirmed": decision == "accept" || decision == "acceptForSession"})
		})
	case "input", "select", "editor":
		req, item, node := r.providerApprovalRecords(id, "strong", "user_input", "", r.run["rootNodeId"])
		node["kind"], node["status"], item["type"] = "user_input_request", "waiting", "user_input_request"
		delete(item, "requestKind")
		delete(item, "prompt")
		choices := []object{}
		for _, opt := range arrayField(event, "options") {
			if v, ok := opt.(string); ok {
				choices = append(choices, object{"label": v, "description": v})
			}
		}
		item["questions"] = []object{{"id": id, "header": "Pi", "question": title, "options": choices}}
		return r.storeLiveQuestion(&liveQuestion{instance: rawString(r.selection, "instanceId"), request: req, item: item, node: node, deliver: func(answers object) error {
			v, ok := answers[id].(string)
			if !ok {
				if a := arrayField(answers, id); len(a) > 0 {
					v, ok = a[0].(string)
				}
			}
			if !ok {
				return send(object{"cancelled": true})
			}
			return send(object{"value": v})
		}})
	}
	return "", nil
}
