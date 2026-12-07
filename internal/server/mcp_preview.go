package server

import (
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/google/uuid"
)

//go:embed mcp_preview_tools.json
var previewToolSchema []byte

var previewTools = sync.OnceValue(func() []object {
	var catalog []object
	if err := json.Unmarshal(previewToolSchema, &catalog); err != nil {
		panic(err)
	}
	for _, tool := range catalog {
		if tool["name"] == "preview_dialog" {
			tool["outputSchema"] = catalog[0]["outputSchema"]
		}
	}
	return catalog
})

func isPreviewTool(name string) bool {
	return slices.ContainsFunc(previewTools(), func(t object) bool { return t["name"] == name })
}

const browserAccessOff = "MCP credential does not grant the preview capability: browser preview tools are off for this thread. Do not retry them. To check a page, use a headless browser from the shell, such as Playwright, or curl. The user can turn on \"Agent browser access\" in Settings; it applies when the agent session next starts."

func previewError(op, tag, message string) object {
	if op != "snapshot" {
		return mcpTextError(message)
	}
	res := mcpTextError("Preview snapshot failed: " + message)
	res["structuredContent"] = object{"error": object{"_tag": tag, "operation": op, "failureCount": 1, "message": message}}
	return res
}

func (m *previewSessions) agentTarget(thread, owner, explicit string) (*chromePage, int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := cmp.Or(explicit, m.current[owner])
	var own, last *chromePage
	count := 0
	for _, tab := range m.tabs {
		p := m.pages[str(tab, "tabId")]
		if p == nil || p.thread != thread {
			continue
		}
		last = p
		if p.owner == owner {
			own = p
			count++
		}
	}
	if id != "" {
		p := m.pages[id]
		if p != nil && p.thread == thread {
			return p, count
		}
		if explicit != "" {
			return nil, count
		}
	}
	if own != nil {
		return own, count
	}
	return last, count
}

func (m *previewSessions) remember(p *chromePage, owner string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pages[p.id] != p {
		return
	}
	if m.current == nil {
		m.current = make(map[string]string)
	}
	m.current[owner] = p.id
}

func (m *previewSessions) agentStatus(thread, owner string, target *chromePage) object {
	profiles := []object{{"id": "default", "name": "Default"}, {"id": "incognito", "name": "Incognito", "incognito": true}}
	result := object{"available": false, "visible": false, "tabId": nil, "url": nil, "title": nil, "loading": false, "profiles": profiles}
	m.mu.Lock()
	defer m.mu.Unlock()
	if target == nil || m.pages[target.id] != target {
		return result
	}
	var tabs []object
	for _, tab := range m.tabs {
		p := m.pages[str(tab, "tabId")]
		if p == nil || p.thread != thread {
			continue
		}
		p.mu.Lock()
		role := "unclaimed"
		if p.controller != nil {
			role = "human"
		} else if p.owner != "" {
			role = "agent"
		}
		visible, gen, w, h := len(p.viewers) > 0, p.generation, p.width, p.height
		dialog := previewDialogState(p.dialog)
		p.mu.Unlock()
		nav := asObject(tab["navStatus"])
		row := object{"tabId": p.id, "url": nil, "ownedByCaller": p.owner == owner, "owner": role, "visible": visible}
		if url := str(nav, "url"); url != "" && url != "about:blank" {
			row["url"] = url
		}
		copyPreviewFields(row, tab, "profileId")
		tabs = append(tabs, row)
		if p != target {
			continue
		}
		result["available"], result["tabId"], result["url"], result["visible"] = true, p.id, row["url"], visible
		if title := str(nav, "title"); title != "" {
			result["title"] = title
		}
		result["loading"] = nav["_tag"] == "Loading"
		result["dialog"], result["fileChooser"], result["downloads"] = dialog, nil, []object{}
		result["control"] = object{"owner": role, "ownedByCaller": p.owner == owner, "generation": gen}
		result["viewportSetting"], result["viewport"] = tab["viewport"], object{"width": w, "height": h}
	}
	result["tabs"] = tabs
	return result
}

func previewNavURL(args object) (string, error) {
	raw := str(args, "url")
	if t := asObject(args["target"]); t != nil {
		if t["kind"] == "url" {
			raw = str(t, "url")
		} else {
			path := str(t, "path")
			if path != "" && !strings.HasPrefix(path, "/") {
				path = "/" + path
			}
			raw = fmt.Sprintf("%s://localhost:%d%s", cmp.Or(str(t, "protocol"), "http"), int(queueNumber(t, "port")), path)
		}
	}
	if raw == "" {
		return "", nil
	}
	return normalizePreviewURL(raw)
}

func (s *Server) mcpPreviewList(thread string, args object) object {
	v, _ := s.previewRequest("preview.list", object{"threadId": thread})
	result := v.(object)
	tabs := result["sessions"].([]object)
	start := int(min(max(0, queueNumber(args, "cursor")), float64(len(tabs))))
	end := start + min(cmp.Or(int(queueNumber(args, "limit")), 20), len(tabs)-start)
	result["sessions"], result["nextCursor"] = tabs[start:end], nil
	if end < len(tabs) {
		result["nextCursor"] = end
	}
	return mcpToolResult(jsJSON(result))
}

func (s *Server) mcpPreview(ctx context.Context, caller mcpCaller, name string, args object) object {
	op := strings.TrimPrefix(strings.TrimPrefix(name, "t3_"), "preview_")
	write := op != "status" && op != "snapshot" && op != "list" && op != "wait_for"
	if write {
		if _, err := s.mcpActiveCaller(ctx, caller, true); err != nil {
			return mcpQueueError(err)
		}
	}
	if !caller.browser {
		return previewError(op, "PreviewAutomationUnavailableError", browserAccessOff)
	}
	thread := caller.thread
	owner := s.id + "\x00" + caller.namespace + "\x00" + thread
	explicit := str(args, "tabId")
	p, count := s.previews.agentTarget(thread, owner, explicit)
	switch op {
	case "list":
		return s.mcpPreviewList(thread, args)
	case "status":
		if p != nil {
			s.previews.remember(p, owner)
		}
		return mcpToolResult(jsJSON(s.previews.agentStatus(thread, owner, p)))
	case "close":
		if p == nil {
			_, _ = s.previewRequest("preview.close", object{"threadId": thread, "tabId": explicit})
			return mcpToolResult("{}")
		}
	}
	isNew := false
	raw, err := previewNavURL(args)
	if err != nil {
		var failure *rpcFailure
		if errors.As(err, &failure) {
			return mcpTextError(str(asObject(failure.value["cause"]), "message"))
		}
		return mcpTextError(err.Error())
	}
	if op == "navigate" && (raw == "" || args["url"] != nil && args["target"] != nil) {
		return mcpTextError("Pass exactly one of url or target.")
	}
	if op == "open" {
		reuse := args["reuseExistingTab"] != false
		if reuse && explicit == "" && count > 1 {
			return mcpTextError("Multiple tabs are open. Pass tabId or reuseExistingTab=false.")
		}
		if !reuse || explicit == "" && (p == nil || p.owner != owner) {
			input := object{"threadId": thread, "runtime": "server", "reveal": false, "automationOwner": owner}
			if args["target"] == nil && raw != "" {
				input["url"] = raw
			}
			if id := str(args, "profileId"); id != "" {
				profile := strings.ToLower(id)
				if profile != "default" && profile != "incognito" {
					return mcpTextError(fmt.Sprintf("No browser profile is named %q. Use one of: Default (id default), Incognito (id incognito).", id))
				}
				input["profileId"] = profile
			}
			tab, e := s.previewRequest("preview.openAgent", input)
			if e != nil {
				return mcpTextError(e.Error())
			}
			p, _ = s.previews.agentTarget(thread, owner, str(tab.(object), "tabId"))
			isNew = true
		}
	}
	if p == nil {
		msg := "No active preview tab was found for " + op + ". Call preview_open first."
		if explicit != "" {
			msg = "Preview tab " + explicit + " was not found for " + op + ". Omit tabId to use the current tab, or call preview_open."
		}
		return previewError(op, "PreviewAutomationTabNotFoundError", msg)
	}
	return p.runAgentRequest(ctx, owner, op, args, raw, isNew)
}

func (p *chromePage) runAgentRequest(ctx context.Context, owner, op string, args object, raw string, isNew bool) object {
	s, thread := p.server, p.thread
	timeout := 15 * time.Second
	if isNew {
		timeout = 11 * time.Minute
	} else if ms := queueNumber(args, "timeoutMs"); ms > 0 {
		timeout = time.Duration(ms) * time.Millisecond
	}
	request, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	select {
	case p.automation <- struct{}{}:
		defer func() { <-p.automation }()
	case <-request.Done():
		return mcpTextError(request.Err().Error())
	}
	select {
	case <-p.ready:
	case <-request.Done():
		return mcpTextError(request.Err().Error())
	}
	if p.err != nil {
		if isNew {
			_, _ = s.previewRequest("preview.close", object{"threadId": thread, "tabId": p.id})
		}
		return previewError(op, "PreviewAutomationExecutionError", p.err.Error())
	}
	browser, stop := context.WithCancel(p.browserCtx)
	defer stop()
	unlink := context.AfterFunc(request, stop)
	defer unlink()
	if op != "snapshot" && op != "wait_for" {
		p.mu.Lock()
		if p.controller != nil || p.owner != "" && p.owner != owner || op == "close" && p.owner == "" {
			reason := "This tab belongs to another agent session. You can read it, but open your own tab to act."
			if p.controller != nil {
				reason = "A human controls this tab."
			} else if p.owner == "" {
				reason = "This tab has no agent owner. Ask the user to close it in the browser panel."
			}
			p.mu.Unlock()
			return mcpTextError(reason)
		}
		p.cancelAgent = stop
		p.mu.Unlock()
		defer func() { p.mu.Lock(); p.cancelAgent = nil; p.mu.Unlock() }()
	}
	return p.performAgentRequest(browser, owner, op, args, raw, isNew)
}

func (p *chromePage) performAgentRequest(browser context.Context, owner, op string, args object, raw string, isNew bool) object {
	s, thread := p.server, p.thread

	if op == "close" {
		_, _ = s.previewRequest("preview.close", object{"threadId": thread, "tabId": p.id})
		return mcpToolResult("{}")
	}
	if op == "act" || op == "wait_for" {
		return p.agentInteraction(browser, op, args)
	}
	if op == "snapshot" {
		return p.snapshotResult(browser, args)
	}
	switch op {
	case "evaluate":
		return p.evaluatePreview(browser, args)
	case "resize", "set_appearance":
		return p.changeAgentPreview(browser, op, args)
	case "dialog":
		if err := p.resolveDialog(browser, args); err != nil {
			return mcpTextError(err.Error())
		}
		return mcpToolResult(jsJSON(s.previews.agentStatus(thread, owner, p)))
	}
	if raw != "" && (!isNew || args["target"] != nil) {
		start := now()
		var err error
		if args["readiness"] == "none" {
			err = chromedp.FromContext(browser).Target.Call(browser, "Page.navigate", object{"url": raw}, nil)
		} else {
			err = chromedp.Do(browser, chromedp.Navigate(raw))
		}
		p.recordAction("navigate", start, err)
		if err != nil {
			return mcpTextError(err.Error())
		}
	}
	p.refreshNavigation(browser)
	if op == "open" {
		show := args["open"]
		if show == nil {
			show = args["show"]
		}
		if show != false {
			p.update(object{"reveal": true, "revealRequest": object{"id": uuid.NewString(), "force": show == true}}, "navigated")
		}
	}
	s.previews.remember(p, owner)
	return mcpToolResult(jsJSON(s.previews.agentStatus(thread, owner, p)))
}
