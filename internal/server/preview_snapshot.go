package server

import (
	"cmp"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
	"github.com/google/uuid"

	"t3go/internal/extras"
)

//go:embed previewaria/snapshot.js
var previewSnapshotScript string

func shortBrowserURL(raw string) string {
	if strings.HasPrefix(strings.ToLower(raw), "data:") {
		media, _, _ := strings.Cut(raw[5:], ",")
		media, _, _ = strings.Cut(media, ";")
		if len(media) > 128 || !browserMediaType.MatchString(media) {
			media = ""
		}
		return "data:" + media + ",…"
	}
	return raw
}

var browserMediaType = regexp.MustCompile(`^[\w.+-]+/[\w.+-]+$`)
var screenshotSlug = regexp.MustCompile(`[^a-z0-9]+`)

func pushBrowserLog(entries []object, row object) []object {
	if len(entries) >= 100 {
		entries = slices.Delete(entries, 0, 1)
	}
	return append(entries, row)
}

func (p *chromePage) recordBrowserEvent(event any) {
	switch e := event.(type) {
	case *network.EventRequestWillBeSent:
		if e.Request == nil {
			return
		}
		p.mu.Lock()
		if p.requests == nil {
			p.requests = make(map[network.RequestID]object)
		}
		p.requests[e.RequestID] = object{"url": shortBrowserURL(e.Request.URL), "method": e.Request.Method}
		p.mu.Unlock()
	case *network.EventResponseReceived:
		if e.Response == nil {
			return
		}
		p.mu.Lock()
		row := p.requests[e.RequestID]
		delete(p.requests, e.RequestID)
		if row != nil {
			row["url"], row["status"], row["failed"], row["timestamp"] = shortBrowserURL(e.Response.URL), e.Response.Status, false, now()
			p.networkLog = pushBrowserLog(p.networkLog, row)
		}
		p.mu.Unlock()
	case *network.EventLoadingFailed:
		p.mu.Lock()
		if row := p.requests[e.RequestID]; row != nil {
			delete(p.requests, e.RequestID)
			row["status"], row["failed"], row["errorText"], row["timestamp"] = nil, true, e.ErrorText, now()
			p.networkLog = pushBrowserLog(p.networkLog, row)
		}
		p.mu.Unlock()
	case *runtime.EventConsoleAPICalled:
		parts := make([]string, 0, len(e.Args))
		for _, a := range e.Args {
			var txt string
			if json.Unmarshal(a.Value, &txt) != nil {
				txt = cmp.Or(a.Description, string(a.Value))
			}
			parts = append(parts, txt)
		}
		p.mu.Lock()
		p.consoleLog = pushBrowserLog(p.consoleLog, object{"timestamp": now(), "level": string(e.Type), "text": utf16Prefix(strings.Join(parts, " "), 2000)})
		p.mu.Unlock()
	}
}

func (p *chromePage) recordAction(action, start string, err error) {
	row := object{"id": uuid.NewString(), "action": action, "startedAt": start, "completedAt": now(), "status": "succeeded"}
	if err != nil {
		row["status"], row["error"] = "failed", err.Error()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.actions = pushBrowserLog(p.actions, row)
}

func previewWorld(ctx context.Context, t *chromedp.Target) (int64, error) {
	var doc object
	if err := t.Call(ctx, "Page.getFrameTree", nil, &doc); err != nil {
		return 0, err
	}
	var world struct {
		ExecutionContextID int64 `json:"executionContextId"`
	}
	err := t.Call(ctx, "Page.createIsolatedWorld", object{"frameId": str(asObject(asObject(doc["frameTree"])["frame"]), "id"), "worldName": "t3-preview"}, &world)
	return world.ExecutionContextID, err
}

func previewEval(ctx context.Context, t *chromedp.Target, world int64, expression string) (object, error) {
	var res object
	err := t.Call(ctx, "Runtime.evaluate", object{"contextId": world, "expression": expression, "returnByValue": true}, &res)
	if err != nil {
		return nil, err
	}
	if ex := asObject(res["exceptionDetails"]); ex != nil {
		return nil, errors.New(cmp.Or(str(asObject(ex["exception"]), "description"), str(ex, "text")))
	}
	value := asObject(asObject(res["result"])["value"])
	if value == nil {
		return nil, errors.New("The page returned no snapshot.")
	}
	return value, nil
}

func (p *chromePage) captureMetadata(ctx context.Context) (object, error) {
	if extras.PreviewRenderer == "" {
		return nil, errors.New("browser accessibility snapshots require a t3go extras build")
	}
	t := chromedp.FromContext(ctx).Target
	world, err := previewWorld(ctx, t)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	p.snapshotControl = p.generation
	p.mu.Unlock()
	p.snapshotSeq++
	prefix := "t3-" + p.refPrefix + "-" + strconv.Itoa(p.snapshotSeq) + "-"
	expr := "if(typeof playwrightAria==='undefined'){" + extras.PreviewRenderer + "}\n" + previewSnapshotScript + "\nt3CaptureSnapshot(" + jsJSON(prefix) + ")"
	result, err := previewEval(ctx, t, world, expr)
	if err != nil {
		return nil, err
	}
	result["url"] = shortBrowserURL(str(result, "url"))
	p.mu.Lock()
	defer p.mu.Unlock()
	for key, entries := range map[string][]object{"networkEntries": p.networkLog, "consoleEntries": p.consoleLog, "actionTimeline": p.actions} {
		result[key] = append([]object{}, entries[max(0, len(entries)-40):]...)
	}
	return result, nil
}

func browserPNG(ctx context.Context, width, height, scale float64) ([]byte, error) {
	var res struct {
		Data []byte `json:"data"`
	}
	err := chromedp.FromContext(ctx).Target.Call(ctx, "Page.captureScreenshot", object{"format": "png", "captureBeyondViewport": false, "clip": object{"x": 0, "y": 0, "width": width, "height": height, "scale": scale}}, &res)
	return res.Data, err
}

func (s *Server) savePreviewPNG(raw string, data []byte) (string, error) {
	u, _ := url.Parse(raw)
	var slug string
	if u != nil {
		slug = strings.Trim(screenshotSlug.ReplaceAllString(strings.ToLower(u.Hostname()), "-"), "-")
	}
	slug = cmp.Or(strings.TrimRight(utf16Prefix(slug, 40), "-"), "site")
	dir := filepath.Join(s.dir, "browser-artifacts")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, "browser-screenshot-"+slug+"-"+strconv.FormatInt(time.Now().UnixMilli(), 36)+"-"+uuid.NewString()[:8]+".png")
	return path, os.WriteFile(path, data, 0600)
}

func (p *chromePage) snapshotResult(ctx context.Context, args object) object {
	fail := func(err error) object {
		return previewError("snapshot", "PreviewAutomationExecutionError", err.Error())
	}
	result, err := p.captureMetadata(ctx)
	if err != nil {
		return fail(err)
	}
	w, h, ratio := queueNumber(result, "width"), queueNumber(result, "height"), queueNumber(result, "ratio")
	delete(result, "width")
	delete(result, "height")
	delete(result, "ratio")
	if w <= 0 || h <= 0 || ratio <= 0 {
		return fail(errors.New("The page viewport could not be measured."))
	}
	scale := math.Min(1, 1280/(w*ratio))
	image, save := args["includeImage"] == true, args["save"] == true
	var png []byte
	if image || save {
		factor := scale
		if save {
			factor = 1
		}
		png, err = browserPNG(ctx, w, h, factor)
		if err != nil {
			return fail(err)
		}
		if save {
			path, e := p.server.savePreviewPNG(str(result, "url"), png)
			if e != nil {
				return fail(e)
			}
			if !image {
				return mcpToolResult(jsJSON(object{"url": result["url"], "screenshotPath": path}))
			}
			result["screenshotPath"] = path
			if scale < 1 {
				png, err = browserPNG(ctx, w, h, scale)
				if err != nil {
					return fail(err)
				}
			}
		}
	}
	result["screenshot"] = object{"mimeType": "image/png", "width": math.Round(w * ratio * scale), "height": math.Round(h * ratio * scale)}
	omitted := boundPreviewSnapshot(result)
	content := []object{{"type": "text", "text": jsJSON(object{"url": result["url"]})}, {"type": "text", "text": jsJSON(result)}}
	if len(omitted) > 0 {
		content = append(content, object{"type": "text", "text": "Snapshot text was bounded. Omitted: " + strings.Join(omitted, "; ") + "."})
		result["omitted"] = omitted
	}
	if image {
		content = append(content, object{"type": "image", "data": base64.StdEncoding.EncodeToString(png), "mimeType": "image/png"})
	}
	return object{"isError": false, "structuredContent": result, "content": content}
}

func boundPreviewSnapshot(page object) []string {
	var omitted []string
	for _, key := range []string{"title", "url", "visibleText"} {
		limit := 2048
		if key == "visibleText" {
			limit = 8000
		}
		if v := str(page, key); jsLength(v) > limit {
			page[key] = utf16Prefix(v, limit) + "…"
			omitted = append(omitted, key)
		}
	}
	for _, key := range []string{"actionTimeline", "networkEntries", "consoleEntries"} {
		rows := page[key].([]object)
		for len(rows) > 0 && len(jsJSON(page)) > 20000 {
			rows = rows[1:]
			page[key] = rows
			if !slices.Contains(omitted, key) {
				omitted = append(omitted, key)
			}
		}
	}
	for len(jsJSON(page)) > 20000 {
		key := "visibleText"
		if jsLength(str(page, key)) < jsLength(str(page, "accessibilityTree"))/2 {
			key = "accessibilityTree"
		}
		old := str(page, key)
		if len(old) < 2 {
			break
		}
		page[key] = utf16Prefix(old, jsLength(old)/2) + "…"
		if !slices.Contains(omitted, key) {
			omitted = append(omitted, key)
		}
	}
	return omitted
}
