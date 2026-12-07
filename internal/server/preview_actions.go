package server

import (
	"cmp"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"
)

//go:embed previewaria/action.js
var previewTargetScript string

func previewActArguments(args object) string {
	action := str(args, "action")
	shape, ok := storageContracts.Roots["preview-action:"+action]
	if !ok {
		return "Unknown action."
	}
	var issues []string
	mcpProjectObject(storageContracts.Nodes[shape], args, "", &issues)
	if len(issues) > 0 {
		return strings.Join(issues, "\n")
	}
	loc := args["selector"] != nil || args["locator"] != nil
	if args["selector"] != nil && args["locator"] != nil {
		return "Provide at most one of selector or locator."
	}
	switch action {
	case "click", "hover":
		if (args["x"] == nil) != (args["y"] == nil) {
			return "Coordinates require both x and y."
		}
		if loc == (args["x"] != nil) {
			return "Provide exactly one target."
		}
	case "select":
		if !loc {
			return "Provide exactly one of selector or locator."
		}
	case "scroll":
		if args["deltaX"] == nil && args["deltaY"] == nil {
			return "Provide deltaX or deltaY."
		}
	}
	return ""
}

func (p *chromePage) actionTarget(ctx context.Context, args object) (object, error) {
	t := chromedp.FromContext(ctx).Target
	tick := time.NewTicker(75 * time.Millisecond)
	defer tick.Stop()
	for {
		world, err := previewWorld(ctx, t)
		if err == nil {
			p.mu.Lock()
			valid := p.snapshotControl == p.generation
			p.mu.Unlock()
			expr := previewTargetScript + "\nt3ActionTarget(" + jsJSON(args) + "," + jsJSON(valid) + ")"
			var point object
			point, err = previewEval(ctx, t, world, expr)
			if err == nil {
				if msg := str(point, "error"); msg != "" {
					return nil, errors.New(msg)
				}
				if point["ready"] == true {
					return point, nil
				}
			}
		}
		if err != nil && (args["action"] != "wait_for" || !strings.Contains(err.Error(), "context")) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-tick.C:
		}
	}
}

func previewKey(ctx context.Context, args object) error {
	key := str(args, "key")
	if utf8.RuneCountInString(key) != 1 {
		var found bool
		for r, desc := range kb.Keys {
			if desc.Key == key || desc.Code == key {
				key = string(r)
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("Unknown key %q.", key)
		}
	}
	modifiers := []chromedp.Modifier{}
	for _, mod := range arrayField(args, "modifiers") {
		switch mod {
		case "Alt":
			modifiers = append(modifiers, chromedp.ModifierAlt)
		case "Control":
			modifiers = append(modifiers, chromedp.ModifierCtrl)
		case "Meta":
			modifiers = append(modifiers, chromedp.ModifierMeta)
		case "Shift":
			modifiers = append(modifiers, chromedp.ModifierShift)
		}
	}
	return chromedp.Do(ctx, chromedp.KeyEvent(key, chromedp.KeyModifiers(modifiers...)))
}

func (p *chromePage) act(ctx context.Context, args object) (object, error) {
	action := str(args, "action")
	if action == "press" {
		return object{}, previewKey(ctx, args)
	}
	if action == "upload" {
		for _, path := range arrayField(args, "paths") {
			if path, ok := path.(string); !ok || !filepath.IsAbs(path) {
				return nil, fmt.Errorf("Upload paths must be absolute: %s", path)
			}
		}
		if args["locator"] == nil && args["selector"] == nil {
			return nil, errors.New("No file picker is open. Click the page's upload control first, or pass the file input's locator.")
		}
	}
	target := chromedp.FromContext(ctx).Target
	mouse := func(typ string, point object, button string, buttons, count int) error {
		return target.Call(ctx, "Input.dispatchMouseEvent", object{"type": typ, "x": point["x"], "y": point["y"], "button": button, "buttons": buttons, "clickCount": count}, nil)
	}
	if action == "drag" {
		src, err := p.actionTarget(ctx, object{"action": "hover", "locator": args["source"]})
		if err != nil {
			return nil, err
		}
		dst, err := p.actionTarget(ctx, object{"action": "hover", "locator": args["target"]})
		if err != nil {
			return nil, err
		}
		if err = mouse("mouseMoved", src, "none", 0, 0); err != nil {
			return nil, err
		}
		if err = mouse("mousePressed", src, "left", 1, 1); err != nil {
			return nil, err
		}
		if err = mouse("mouseMoved", dst, "left", 1, 0); err != nil {
			return nil, err
		}
		return object{}, mouse("mouseReleased", dst, "left", 0, 1)
	}
	point, err := p.actionTarget(ctx, args)
	if err != nil {
		return nil, err
	}
	switch action {
	case "upload":
		world, e := previewWorld(ctx, target)
		if e != nil {
			return nil, e
		}
		var reply object
		err = target.Call(ctx, "Runtime.evaluate", object{"contextId": world, "expression": "globalThis.t3UploadInput", "objectGroup": "t3-preview-upload"}, &reply)
		if err != nil {
			return nil, err
		}
		id := str(asObject(reply["result"]), "objectId")
		if id == "" {
			return nil, errors.New("The page changed before the upload.")
		}
		defer target.Call(ctx, "Runtime.releaseObjectGroup", object{"objectGroup": "t3-preview-upload"}, nil)
		err = target.Call(ctx, "DOM.setFileInputFiles", object{"objectId": id, "files": args["paths"]}, nil)
	case "hover", "click":
		if err = mouse("mouseMoved", point, "none", 0, 0); err != nil || action == "hover" {
			return object{}, err
		}
		button := cmp.Or(str(args, "button"), "left")
		for i := 1; i <= cmp.Or(int(queueNumber(args, "clickCount")), 1); i++ {
			if err = mouse("mousePressed", point, button, map[string]int{"left": 1, "right": 2, "middle": 4}[button], i); err != nil {
				return nil, err
			}
			if err = mouse("mouseReleased", point, button, 0, i); err != nil {
				return nil, err
			}
		}
	case "type":
		if args["clear"] == true && str(args, "text") == "" {
			return object{}, chromedp.Do(ctx, chromedp.KeyEvent(kb.Backspace))
		}
		err = target.Call(ctx, "Input.insertText", object{"text": str(args, "text")}, nil)
	case "select":
		return object{"selected": point["selected"]}, nil
	}
	return object{}, err
}

func (p *chromePage) agentInteraction(ctx context.Context, op string, args object) object {
	var result object
	var err error
	if op == "wait_for" {
		if args["text"] == nil && args["locator"] == nil && args["selector"] == nil && args["urlIncludes"] == nil {
			return mcpTextError("Provide at least one wait condition.")
		}
		data := maps.Clone(args)
		data["action"] = op
		_, err = p.actionTarget(ctx, data)
		result = object{}
	} else {
		if issue := previewActArguments(args); issue != "" {
			return mcpToolFailure("invalid_request", issue)
		}
		start := now()
		result, err = p.act(ctx, args)
		p.recordAction(str(args, "action"), start, err)
	}
	if err != nil {
		return mcpTextError(err.Error())
	}
	location, err := chromedp.Run(ctx, chromedp.Location())
	if err != nil {
		location = ""
	}
	return previewActionResult(location, result)
}

func previewActionResult(location string, result object) object {
	if len(location) <= 4096 && (strings.HasPrefix(location, "http://") || strings.HasPrefix(location, "https://")) {
		result["toolIcon"] = object{"_tag": "website", "pageUrl": location}
	}
	return mcpToolResult(jsJSON(result))
}
