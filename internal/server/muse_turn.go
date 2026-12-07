package server

import (
	"cmp"
	"context"
	"errors"

	"path/filepath"
	"slices"

	"time"

	"github.com/google/uuid"
	"t3go/internal/codex"
)

func museID() string { return uuid.Must(uuid.NewV7()).String() }

func (t *turn) executeMuse(ctx context.Context, input string, started func()) error {
	if t.thread["interactionMode"] == "plan" {
		return errors.New("Muse does not support dedicated Plan mode")
	}
	settings, err := t.s.runtimeSettings()
	if err != nil {
		return err
	}
	instance := rawString(t.selection, "instanceId")
	entry := asObject(asObject(settings["providerInstances"])[instance])
	var args = []string{"serve", "--trust-workspace"}
	approval, profile := "promptUnmatched", ":ask-me"
	if t.s.policy.clampMode(rawString(t.thread, "runtimeMode")) == "full-access" {
		args = append(args, "--disable-sandbox")
		approval, profile = "allowAll", ":unrestricted"
	}
	life, cancel := context.WithCancel(ctx)
	defer cancel()
	limit := time.AfterFunc(30*time.Second, cancel)
	defer limit.Stop()
	cli, init, err := t.s.openMuse(life, entry, t.cwd, args, true)
	if err != nil {
		return err
	}
	defer cli.Close()
	if !slices.ContainsFunc(arrayField(init, "grantedCapabilities"), func(v any) bool { value, _ := v.(string); return value == "sessionMcp" }) {
		return errors.New("update Muse Code to a version that supports session MCP servers")
	}
	err = t.s.exportReaders.QueryRowContext(ctx, "SELECT coalesce(provider_session_id,?) FROM orchestration_v2_projection_provider_threads WHERE provider_thread_id=?", codexSessionID(instance), t.run["providerThreadId"]).Scan(&t.providerSessionID)
	if err != nil {
		return err
	}
	token, release := t.s.threadMcpCredential(t.thread, instance)
	defer release()
	native := cmp.Or(t.native, museID())
	workspace, err := filepath.EvalSymlinks(t.cwd)
	if err != nil {
		return err
	}
	params := object{"sessionId": native, "commandId": museID(), "permissionProfile": profile, "config": object{"mcpServers": object{"t3-code": object{"transport": "streamableHttp", "mode": "optional", "url": t.s.mcpEndpoint, "headers": object{"Authorization": "Bearer " + token}}}}}
	model := rawString(t.selection, "model")
	method, stage := "session/start", sessionAttach
	if t.native == "" {
		params["workspaceRoot"], params["providerId"], params["approvalMode"] = workspace, "meta", approval
		if model != "" && model != "default" {
			params["modelId"] = model
		}
	} else {
		method, stage = "session/resume", sessionResume
		params["excludeItems"] = true
	}
	if err = t.publishProviderSession(stage); err != nil {
		return err
	}
	opened, err := cli.Call(method, params)
	if err != nil {
		return err
	}
	session := asObject(opened["session"])
	if session["sessionId"] != native || asObject(opened["history"])["noneReason"] == "projectionUnavailable" {
		return errors.New("Muse did not attach the requested session")
	}
	if t.native != "" {
		if _, err = cli.Call("session/setApprovalMode", object{"commandId": museID(), "sessionId": native, "mode": approval}); err != nil {
			return err
		}
		if err = t.publishProviderSession(sessionResumed); err != nil {
			return err
		}
	}
	if model != "" && model != "default" && model != session["modelId"] {
		if _, err = cli.Call("session/setModel", object{"commandId": museID(), "sessionId": native, "model": object{"modelId": model, "providerId": "meta"}}); err != nil {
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
	parts, err := t.s.attachmentInput("muse", outputPrompt(text, t.run["outputSchema"]), t.attachments)
	if err != nil {
		return err
	}
	id := museID()
	run := museTurn{turn: t, cli: cli, session: native, id: id, agents: map[string]bool{}}
	defer func() {
		for _, id := range run.questions {
			t.s.questions.Delete(id)
		}
	}()
	// A short turn can finish before Muse acknowledges turn/start.
	var early []codex.Frame
	cli.Event = func(f codex.Frame) error {
		if len(f.ID) > 0 {
			return run.event(ctx, f)
		}
		early = append(early, f)
		return nil
	}
	params = object{"commandId": id, "sessionId": native, "input": parts, "displayText": cmp.Or(input, "Image attachment"), "workspaceRoots": []string{workspace}, "ifBusy": "queue"}
	effort, _ := modelOption(t.selection, "reasoningEffort").(string)
	t.s.mu.Lock()
	row := t.s.providers.byID[instance]
	t.s.mu.Unlock()
	for _, m := range providerRows(row["models"]) {
		if m["slug"] != model && !(model == "default" && m["isDefault"] == true) {
			continue
		}
		model = rawString(m, "slug")
		for _, opt := range providerRows(asObject(m["capabilities"])["optionDescriptors"]) {
			if opt["id"] == "reasoningEffort" && effort == "" {
				effort = rawString(opt, "currentValue")
			}
		}
		break
	}
	parts = append([]object{{"type": "text", "text": t.runtimeInstructions("Muse Code", model, effort)}}, parts...)
	params["input"] = parts
	if effort != "" {
		params["reasoningEffort"] = effort
	}
	ack, err := cli.Call("turn/start", params)
	if err != nil {
		return err
	}
	if ack["turnId"] != id {
		return errors.New("Muse admitted an unowned turn")
	}
	if err = t.acceptProviderTurn(object{"id": id}); err != nil {
		return err
	}
	if delivery != nil {
		if err = t.saveHandoffDelivery(delivery, native, "inline"); err != nil {
			return err
		}
	}
	limit.Stop()
	t.s.mu.Lock()
	t.interrupt = func() error {
		stop, done := context.WithTimeout(life, 5*time.Second)
		defer done()
		err := cli.Control(stop, "turn/interrupt", object{"commandId": museID(), "sessionId": native, "turnId": id})
		if err != nil {
			cancel()
		}
		return err
	}
	t.s.mu.Unlock()
	started()
	cli.Event = func(f codex.Frame) error { return run.event(ctx, f) }
	for _, f := range early {
		if err = cli.Event(f); err != nil {
			return err
		}
	}
	for !run.done {
		if err = cli.Read(); err != nil {
			return err
		}
	}
	return nil
}

type museTurn struct {
	*turn
	questions   []string
	cli         *codex.Client
	session, id string
	agents      map[string]bool
	done        bool
}

func (r *museTurn) event(ctx context.Context, f codex.Frame) error {
	p := f.Params
	if len(f.ID) > 0 {
		if f.Method == "approval/request" || f.Method == "userInput/request" {
			return r.cli.Reply(f, object{})
		}
		return r.cli.Reject(f)
	}
	if p["sessionId"] != r.session {
		return nil
	}
	if tid := rawString(p, "turnId"); tid != "" && tid != r.id {
		return nil
	}
	switch f.Method {
	case "turn/completed":
		if p["turnId"] != r.id {
			return nil
		}
		r.done = true
		switch p["terminal"] {
		case "completed":
			return nil
		case "interrupted", "cancelled", "aborted":
			return errTurnInterrupted
		}
		return errors.New(cmp.Or(rawString(asObject(p["error"]), "message"), rawString(p, "reason"), "Muse turn failed"))
	case "item/started", "item/updated", "item/completed":
		it := asObject(p["item"])
		id := rawString(it, "itemId")
		if it["turnId"] != r.id || id == "" {
			return nil
		}
		if it["kind"] == "agentMessage" {
			r.agents[id] = true
			if full, ok := it["text"].(string); ok {
				reply := r.providerReply(id)
				if reply.text != full {
					reply.text = full
					return r.flushReply(reply, false)
				}
			}
		}
		if it["kind"] == "toolCall" {
			status := rawString(it, "status")
			if status == "inProgress" {
				status = "running"
			}
			return r.projectNativeTool(r.session+":"+id, id, status, object{"type": "dynamic_tool", "toolName": it["tool"], "input": it["args"]}, rawString(it, "visibleOutput"))
		}
	case "item/delta":
		id := rawString(p, "itemId")
		if r.agents[id] && p["field"] == "text" {
			return r.appendReplyText(r.providerReply(id), rawString(p, "delta"))
		}
	case "approval/requested", "approval/updated":
		return r.approve(ctx, p)
	case "userInput/requested":
		return r.question(ctx, p)
	}
	return nil
}

func (r *museTurn) approve(ctx context.Context, p object) error {
	subject := asObject(p["subject"])
	kind := "command"
	if subject["kind"] == "file" {
		kind = "file-change"
	}
	req, item, node := r.providerApprovalRecords(rawString(p, "approvalId"), "strong", kind, cmp.Or(rawString(subject, "command"), rawString(subject, "path"), rawString(p, "toolName"), "Muse requests permission"), r.run["rootNodeId"])
	choices := map[string]string{}
	var options []object
	for _, v := range providerRows(p["availableChoices"]) {
		d := map[string]string{"approved": "accept", "approvedForSession": "acceptForSession", "denied": "decline", "deniedPolicyAmendment": "decline", "abort": "cancel"}[rawString(v, "decision")]
		if d == "" || choices[d] != "" {
			continue
		}
		choices[d] = rawString(v, "choiceId")
		options = append(options, object{"decision": d, "label": v["label"]})
	}
	if choices["decline"] == "" {
		choices["decline"] = choices["cancel"]
	}
	item["options"] = options
	return r.awaitApproval(ctx, req, item, node, func(d, _ string) error {
		if choices[d] == "" {
			return errors.New("Muse did not offer this approval decision")
		}
		_, err := r.cli.Call("approval/decide", object{"sessionId": r.session, "commandId": museID(), "approvalId": p["approvalId"], "requirementId": p["currentRequirementId"], "choiceId": choices[d]})
		return err
	})
}

func (r *museTurn) question(ctx context.Context, p object) error {
	native := rawString(p, "userInputId")
	req, item, node := r.providerApprovalRecords(native, "strong", "user_input", "", r.run["rootNodeId"])
	node["kind"], node["status"], item["type"] = "user_input_request", "waiting", "user_input_request"
	delete(item, "requestKind")
	delete(item, "prompt")
	questions := providerRows(p["questions"])
	shown := make([]object, 0, len(questions))
	for _, q := range questions {
		shown = append(shown, object{"id": q["id"], "header": q["header"], "question": q["question"], "options": q["options"]})
	}
	item["questions"] = shown
	id, err := r.storeLiveQuestion(&liveQuestion{instance: rawString(r.selection, "instanceId"), request: req, item: item, node: node, deliver: func(answer object) error {
		wire := []object{}
		for _, q := range questions {
			k := rawString(q, "id")
			values := arrayField(answer, k)
			if v, ok := answer[k].(string); ok {
				values = []any{v}
			}
			selected := []string{}
			a := object{"questionId": k}
			for _, value := range values {
				v, _ := value.(string)
				if slices.ContainsFunc(providerRows(q["options"]), func(o object) bool { return o["label"] == v }) {
					selected = append(selected, v)
				} else if v != "" {
					a["freeText"] = v
				}
			}
			if len(selected) > 0 {
				if note := a["freeText"]; note != nil {
					a["note"] = note
					delete(a, "freeText")
				}
				if asObject(q["selection"])["mode"] == "single" {
					if len(selected) != 1 {
						return errors.New("Muse question requires a single selection")
					}
					a["selectedLabel"] = selected[0]
				} else {
					a["selectedLabels"] = selected
				}
			}
			wire = append(wire, a)
		}
		reply, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		return r.cli.Control(reply, "userInput/answer", object{"commandId": museID(), "sessionId": r.session, "userInputId": native, "answers": wire})
	}})
	if err == nil {
		r.questions = append(r.questions, id)
	}
	return err
}
