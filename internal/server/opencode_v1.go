package server

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

func (s *openCodeServer) detectVersion(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for _, path := range []string{"/api/info", "/global/health"} {
		var info struct {
			Version string
			Healthy bool
		}
		if err := s.get(ctx, path, &info); err != nil {
			continue
		}
		version, ok := policyVersion(info.Version)
		if !ok || path == "/global/health" && !info.Healthy {
			continue
		}
		s.version = info.Version
		s.legacy = version[0] < 2
		return nil
	}
	return errors.New("could not identify the OpenCode server version or authenticate with its password")
}

func (s openCodeServer) probeLegacyCatalog(ctx context.Context, row object) {
	var catalog struct {
		All []struct {
			ID, Name string
			Models   map[string]struct {
				ID, Name string
				Variants map[string]object
			}
		}
		Connected []string
	}
	if err := s.get(ctx, "/provider", &catalog); err != nil {
		row["message"] = err.Error()
		return
	}
	models := []object{}
	for _, p := range catalog.All {
		if !slices.Contains(catalog.Connected, p.ID) {
			continue
		}
		for key, m := range p.Models {
			names := make([]string, 0, len(m.Variants))
			for name := range m.Variants {
				names = append(names, name)
			}
			slices.Sort(names)
			variants := make([]openCodeVariant, 0, len(names))
			for _, name := range names {
				variants = append(variants, openCodeVariant{name})
			}
			models = append(models, object{"slug": p.ID + "/" + cmp.Or(m.ID, key), "name": cmp.Or(m.Name, m.ID, key), "subProvider": p.Name, "isCustom": false, "capabilities": object{"optionDescriptors": openCodeModelOptions(p.ID, variants)}})
		}
	}
	slices.SortFunc(models, func(a, b object) int { return strings.Compare(rawString(a, "slug"), rawString(b, "slug")) })
	row["models"] = models
	if len(models) == 0 {
		row["status"], row["message"] = "warning", "OpenCode did not list any connected models."
		return
	}
	row["status"], row["auth"] = "ready", object{"status": "authenticated"}
	delete(row, "message")
}

func (t *turn) legacyOpenCodeSession(ctx context.Context, c openCodeServer, mcp string) (string, error) {
	var rules []object
	add := func(permission, pattern, action string) {
		rules = append(rules, object{"permission": permission, "pattern": pattern, "action": action})
	}
	mode := t.s.policy.clampMode(rawString(t.thread, "runtimeMode"))
	if mode == "full-access" {
		add("*", "*", "allow")
		add("external_directory", "*", "allow")
	} else {
		for _, action := range []string{"deny", "ask"} {
			for _, p := range []string{"*", "bash", "edit", "webfetch", "websearch", "codesearch", "external_directory", "doom_loop"} {
				add(p, "*", action)
			}
		}
		for _, p := range []string{"question", "read", "glob", "grep", "lsp", "todowrite", "task", "skill"} {
			add(p, "*", "allow")
		}
		add("read", "*.env", "ask")
		add("read", "*.env.*", "ask")
		add("read", "*.env.example", "allow")
		if mode == "auto-accept-edits" {
			add("edit", "*", "allow")
		}
	}
	add("t3-code-*", "*", "deny")
	if mcp != "" {
		add(mcp+"_*", "*", "allow")
	}
	if t.native != "" {
		if err := t.publishProviderSession(sessionResume); err != nil {
			return "", err
		}
		err := c.send(ctx, http.MethodPatch, "/session/"+url.PathEscape(t.native), object{"permission": rules}, nil)
		if err != nil {
			return "", err
		}
		return t.native, t.publishProviderSession(sessionResumed)
	}
	if err := t.publishProviderSession(sessionAttach); err != nil {
		return "", err
	}
	var out struct{ ID string }
	err := c.send(ctx, http.MethodPost, "/session", object{"permission": rules}, &out)
	if err == nil && out.ID == "" {
		err = errors.New("OpenCode returned an empty session ID")
	}
	return out.ID, err
}

var legacyMessageClock struct {
	sync.Mutex
	millis int64
	count  int64
}

func legacyMessageID() string {
	legacyMessageClock.Lock()
	now := time.Now().UnixMilli()
	if now != legacyMessageClock.millis {
		legacyMessageClock.millis = now
		legacyMessageClock.count = 0
	}
	legacyMessageClock.count++
	stamp := uint64(now*4096+legacyMessageClock.count) & 0xffffffffffff
	legacyMessageClock.Unlock()
	return fmt.Sprintf("msg_%012x%s", stamp, rand.Text()[:26]+rand.Text()[:2])
}

func (t *turn) legacyOpenCodePrompt(text string, local bool) (string, object, error) {
	provider, model, ok := strings.Cut(rawString(t.selection, "model"), "/")
	if !ok || model == "" || provider == "" {
		return "", nil, errors.New("OpenCode model must use provider/model format")
	}
	parts, err := t.s.attachmentInput("opencode", outputPrompt(text, t.run["outputSchema"]), t.attachments)
	if err != nil {
		return "", nil, err
	}
	if local {
		for _, v := range t.attachments {
			a := asObject(v)
			mime := rawString(a, "mimeType")
			if asObject(a["source"])["_tag"] == "pasted-text" {
				continue
			}
			if !(nativeImageMIME(mime) || mime == "text/plain" || mime == "application/pdf") {
				continue
			}
			rel := attachmentRelative(a)
			if rel == "" {
				continue
			}
			path := filepath.Join(t.s.attachmentDir(), rel)
			f, e := t.s.openAttachment(path)
			if e != nil {
				continue
			}
			st, e := f.Stat()
			f.Close()
			if e != nil || st.Size() > 20<<20 {
				continue
			}
			path = filepath.ToSlash(path)
			if !strings.HasPrefix(path, "/") {
				path = "/" + path
			}
			uri := url.URL{Scheme: "file", Path: path}
			parts = append(parts, object{"type": "file", "mime": mime, "filename": a["name"], "url": uri.String()})
		}
	}
	id := legacyMessageID()
	agent, _ := modelOption(t.selection, "agent").(string)
	if agent == "" && t.thread["interactionMode"] == "plan" {
		agent = "plan"
	}
	system := harnessRuntimeInfo("OpenCode", rawString(t.selection, "model"), "")
	if local {
		system = strings.TrimSpace(acpInstructions) + "\n\n" + system
	}
	body := object{"messageID": id, "parts": parts, "system": system, "model": object{"providerID": provider, "modelID": model}}
	if agent != "" {
		body["agent"] = agent
	}
	if v, ok := modelOption(t.selection, "variant").(string); ok && v != "" && v != "t3:default" {
		body["variant"] = v
	}
	return id, body, nil
}

func (r *openCodeTurn) legacyEvent(ctx context.Context, kind string, p object) (bool, error) {
	switch kind {
	case "message.updated":
		m := asObject(p["info"])
		if m["sessionID"] != r.session {
			return false, nil
		}
		id := rawString(m, "id")
		if id == r.promptID {
			r.admitted = true
		}
		if m["parentID"] == r.promptID && m["role"] == "assistant" {
			r.speakers[id] = "assistant"
			r.admitted = true
			if e := asObject(m["error"]); e != nil {
				return false, errors.New(cmp.Or(rawString(asObject(e["data"]), "message"), rawString(e, "name"), "OpenCode task failed"))
			}
		}
	case "message.part.updated":
		part := asObject(p["part"])
		if part["sessionID"] != r.session || r.speakers[rawString(part, "messageID")] != "assistant" {
			return false, nil
		}
		id := rawString(part, "id")
		if part["type"] == "text" {
			r.textParts[id] = true
			reply := r.providerReply(id)
			if full, ok := part["text"].(string); ok && full != reply.text {
				reply.text = full
				return false, r.flushReply(reply, false)
			}
		}
		if part["type"] == "tool" {
			st := asObject(part["state"])
			step := "session.tool.called"
			switch st["status"] {
			case "completed":
				step = "session.tool.success"
			case "error":
				step = "session.tool.failed"
			}
			return false, r.tool(step, object{"id": id, "name": part["tool"], "input": st["input"]})
		}
	case "message.part.delta":
		id := rawString(p, "partID")
		if p["sessionID"] == r.session && p["field"] == "text" && r.textParts[id] {
			return false, r.appendReplyText(r.providerReply(id), rawString(p, "delta"))
		}
	case "question.asked":
		if p["sessionID"] == r.session {
			return false, r.legacyQuestion(ctx, p)
		}
	case "permission.asked":
		if p["sessionID"] == r.session {
			return false, r.approval(ctx, object{"id": p["id"], "action": p["permission"], "resources": p["patterns"]})
		}
	case "session.error":
		if p["sessionID"] == r.session {
			return false, errors.New(cmp.Or(rawString(asObject(asObject(p["error"])["data"]), "message"), "OpenCode task failed"))
		}
	case "session.idle", "session.status":
		if r.admitted && p["sessionID"] == r.session && (kind == "session.idle" || asObject(p["status"])["type"] == "idle") {
			return true, nil
		}
	}
	return false, nil
}

var openCodeQuestionChars = regexp.MustCompile(`[^a-z0-9_-]+`)

func (r *openCodeTurn) legacyQuestion(ctx context.Context, p object) error {
	native := rawString(p, "id")
	req, item, node := r.providerApprovalRecords(native, "strong", "user_input", "", r.run["rootNodeId"])
	node["kind"], node["status"], item["type"] = "user_input_request", "waiting", "user_input_request"
	delete(item, "requestKind")
	delete(item, "prompt")
	questions := providerRows(p["questions"])
	shown := make([]object, 0, len(questions))
	for i, q := range questions {
		id := fmt.Sprintf("question-%d", i)
		if h := openCodeQuestionChars.ReplaceAllString(strings.ToLower(strings.TrimSpace(rawString(q, "header"))), "-"); h != "" {
			id += "-" + h
		}
		shown = append(shown, object{"id": id, "header": q["header"], "question": q["question"], "options": q["options"]})
	}
	item["questions"] = shown
	id, err := r.storeLiveQuestion(&liveQuestion{instance: rawString(r.selection, "instanceId"), request: req, item: item, node: node, deliver: func(answers object) error {
		wire := make([][]any, 0, len(shown))
		for _, q := range shown {
			id := rawString(q, "id")
			vals := arrayField(answers, id)
			if v, ok := answers[id].(string); ok && strings.TrimSpace(v) != "" {
				vals = []any{v}
			}
			if vals == nil {
				vals = []any{}
			}
			wire = append(wire, vals)
		}
		reply, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		return r.client.send(reply, http.MethodPost, "/question/"+url.PathEscape(native)+"/reply", object{"answers": wire}, nil)
	}})
	if err == nil {
		r.questions = append(r.questions, id)
	}
	return err
}
