package server

import (
	"cmp"
	"context"
	"math"
	"time"

	"github.com/chromedp/chromedp"
)

func (p *chromePage) handleInput(ctx context.Context, cmd chromeViewerInput) {
	p.mu.Lock()
	owned := p.controller == cmd.from && p.generation == cmd.generation && cmd.from.operate
	p.mu.Unlock()
	if !owned {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	msg := cmd.data
	t := chromedp.FromContext(ctx).Target
	call := func(method string, params object) { _ = t.Call(ctx, method, params, nil) }
	num := func(key string) float64 { n, _ := msg[key].(float64); return n }
	mods := int(num("modifiers"))
	if mods < 0 || mods > 15 {
		mods = 0
	}
	switch msg["type"] {
	case "dialog":
		_ = p.resolveDialog(ctx, msg)
	case "navigate":
		raw, err := normalizePreviewURL(str(msg, "url"))
		if err == nil {
			call("Page.navigate", object{"url": raw})
		}
	case "history":
		h, err := chromedp.Run(ctx, chromedp.NavigationEntries())
		if err != nil {
			return
		}
		next := h.CurrentIndex + 1
		if num("delta") < 0 {
			next = h.CurrentIndex - 1
		}
		if next >= 0 && next < int64(len(h.Entries)) {
			call("Page.navigateToHistoryEntry", object{"entryId": h.Entries[next].ID})
		}
	case "reload":
		call("Page.reload", nil)
	case "stopLoading":
		call("Page.stopLoading", nil)
	case "text":
		call("Input.insertText", object{"text": utf16Prefix(str(msg, "text"), 10000)})
	case "key":
		kind := "rawKeyDown"
		if msg["action"] == "up" {
			kind = "keyUp"
		} else if str(msg, "text") != "" {
			kind = "keyDown"
		}
		params := object{"type": kind, "key": str(msg, "key"), "code": str(msg, "code"), "modifiers": mods, "windowsVirtualKeyCode": int(num("keyCode"))}
		if kind == "keyDown" {
			params["text"], params["unmodifiedText"] = msg["text"], msg["text"]
		}
		call("Input.dispatchKeyEvent", params)
	case "mouse", "wheel":
		action := "mouseMoved"
		if msg["type"] == "wheel" {
			action = "mouseWheel"
		} else if msg["action"] == "down" {
			action = "mousePressed"
		} else if msg["action"] == "up" {
			action = "mouseReleased"
		}
		data := object{"type": action, "x": num("x"), "y": num("y"), "modifiers": mods}
		if action == "mouseWheel" {
			data["deltaX"], data["deltaY"] = num("deltaX"), num("deltaY")
		} else {
			button := str(msg, "button")
			switch button {
			case "left", "middle", "right":
			default:
				button = "none"
			}
			data["button"], data["buttons"] = button, int(num("buttons"))
			if action != "mouseMoved" {
				data["clickCount"] = cmp.Or(int(num("clickCount")), 1)
			}
		}
		call("Input.dispatchMouseEvent", data)
	case "resize":
		width, height := min(3840, int(math.Round(num("width")))), min(2160, int(math.Round(num("height"))))
		if width < 100 || height < 100 {
			return
		}
		p.mu.Lock()
		fill := asObject(p.setting["viewport"])["_tag"] == "fill"
		if fill {
			p.fillWidth, p.fillHeight = width, height
		}
		p.mu.Unlock()
		if fill {
			_ = p.applySettings(ctx)
		}
	}
}
