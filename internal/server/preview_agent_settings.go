package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
)

var previewPresetSizes = map[string][2]int{
	"iphone-se":                {375, 667},
	"iphone-xr":                {414, 896},
	"iphone-12-pro":            {390, 844},
	"iphone-14-pro-max":        {430, 932},
	"pixel-7":                  {412, 915},
	"samsung-galaxy-s8-plus":   {360, 740},
	"samsung-galaxy-s20-ultra": {412, 915},
	"ipad-mini":                {768, 1024},
	"ipad-air":                 {820, 1180},
	"ipad-pro":                 {1024, 1366},
	"surface-pro-7":            {912, 1368},
	"surface-duo":              {540, 720},
	"galaxy-z-fold-5":          {344, 882},
	"asus-zenbook-fold":        {853, 1280},
	"samsung-galaxy-a51-71":    {412, 914},
	"nest-hub":                 {1024, 600},
	"nest-hub-max":             {1280, 800},
}

func previewViewportSetting(args object) (object, error) {
	presetName, orientation := rawString(args, "preset"), rawString(args, "orientation")
	hasDimensions := args["width"] != nil || args["height"] != nil
	switch args["mode"] {
	case "fill":
		if hasDimensions || args["preset"] != nil || args["orientation"] != nil {
			return nil, errors.New("Fill mode does not accept a preset, dimensions, or orientation.")
		}
		return object{"_tag": "fill"}, nil
	case "freeform":
		if args["preset"] != nil || args["orientation"] != nil {
			return nil, errors.New("Freeform mode does not accept a preset or orientation.")
		}
		width, height := queueNumber(args, "width"), queueNumber(args, "height")
		valid := func(n float64) bool { return n >= 240 && n <= 3840 && math.Trunc(n) == n }
		if !valid(width) || !valid(height) {
			return nil, errors.New("Freeform mode requires integer width and height between 240 and 3840.")
		}
		if width*height > 3840*2160 {
			return nil, errors.New("Custom viewport area must not exceed 8294400 pixels.")
		}
		return object{"_tag": "freeform", "width": width, "height": height}, nil
	case "preset":
		if hasDimensions {
			return nil, errors.New("Preset mode does not accept custom dimensions.")
		}
		size, ok := previewPresetSizes[presetName]
		if !ok {
			return nil, fmt.Errorf("Unknown preview viewport preset: %s", presetName)
		}
		if args["orientation"] != nil && orientation != "landscape" && orientation != "portrait" {
			return nil, errors.New("Expected portrait or landscape orientation.")
		}
		width, height := size[0], size[1]
		portrait := height >= width
		if (orientation == "landscape" && portrait) || (orientation == "portrait" && !portrait) {
			width, height = height, width
		}
		return object{"_tag": "preset", "width": float64(width), "height": float64(height), "presetId": presetName}, nil
	default:
		return nil, errors.New("Expected fill, freeform, or preset resize mode.")
	}
}

func (p *chromePage) changeAgentPreview(ctx context.Context, op string, args object) object {
	input := object{"threadId": p.thread, "tabId": p.id}
	result := object{"tabId": p.id}
	tag := "preview.adjust"
	if op == "resize" {
		setting, err := previewViewportSetting(args)
		if err != nil {
			return mcpToolFailure("invalid_request", err.Error())
		}
		tag = "preview.resize"
		input["viewport"], result["setting"] = setting, setting
	} else {
		color := rawString(args, "colorScheme")
		switch color {
		case "system", "light", "dark":
		default:
			return mcpToolFailure("invalid_request", "Expected system, light, or dark color scheme.")
		}
		input["colorScheme"], result["colorScheme"] = color, color
	}
	if err := ctx.Err(); err != nil {
		return mcpTextError(err.Error())
	}
	if _, err := p.server.previewRequest(tag, input); err != nil {
		return mcpTextError(err.Error())
	}
	if err := p.applySettings(ctx); err != nil {
		return mcpTextError(err.Error())
	}
	if op == "resize" {
		p.mu.Lock()
		result["viewport"] = object{"width": p.width, "height": p.height}
		p.mu.Unlock()
	}
	return p.previewPageResult(result)
}

func (p *chromePage) evaluatePreview(ctx context.Context, args object) object {
	expression := rawString(args, "expression")
	if expression == "" || strings.Trim(expression, jsWhitespace) != expression || jsLength(expression) > 64_000 {
		return mcpToolFailure("invalid_request", "Expected a trimmed expression of 1 to 64000 characters.")
	}
	await, ok := args["awaitPromise"].(bool)
	if args["awaitPromise"] != nil && !ok {
		return mcpToolFailure("invalid_request", "awaitPromise must be a boolean.")
	}
	t := chromedp.FromContext(ctx).Target
	var reply struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text      string `json:"text"`
			Exception *struct {
				Description string `json:"description"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
	}
	start := now()
	err := t.Call(ctx, "Runtime.evaluate", object{
		"expression": expression, "awaitPromise": !ok || await, "returnByValue": true,
	}, &reply)
	if x := reply.ExceptionDetails; err == nil && x != nil {
		message := x.Text
		if x.Exception != nil {
			message = cmp.Or(x.Exception.Description, message)
		}
		err = errors.New(utf16Prefix(message, 2048))
	}
	if err == nil && len(reply.Result.Value) > 64*1024 {
		err = errors.New("The evaluation result exceeds 64 KB.")
	}
	p.recordAction("evaluate", start, err)
	if err != nil {
		return mcpTextError(err.Error())
	}
	return p.previewPageResult(object{"value": reply.Result.Value})
}

func (p *chromePage) previewPageResult(result object) object {
	// An evaluation can open a modal dialog and block further page commands.
	status := p.server.previews.agentStatus(p.thread, p.owner, p)
	return previewActionResult(rawString(status, "url"), result)
}

func previewDialogState(dialog *page.EventJavascriptDialogOpening) object {
	if dialog == nil {
		return nil
	}
	return object{"type": string(dialog.Type), "message": dialog.Message, "defaultValue": dialog.DefaultPrompt}
}

func (p *chromePage) updateDialog(dialog *page.EventJavascriptDialogOpening) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.dialog = dialog
	p.snapshotControl = -1
	for v := range p.viewers {
		v.signal()
	}
}

func (p *chromePage) resolveDialog(ctx context.Context, args object) error {
	accept, ok := args["accept"].(bool)
	if !ok {
		return errors.New("accept must be a boolean.")
	}
	input := object{"accept": accept}
	if args["promptText"] != nil {
		text, ok := args["promptText"].(string)
		if !ok {
			return errors.New("promptText must be a string.")
		}
		input["promptText"] = text
	}
	p.mu.Lock()
	dialog := p.dialog
	p.mu.Unlock()
	if dialog == nil {
		return errors.New("No JavaScript dialog is open.")
	}
	t := chromedp.FromContext(ctx).Target
	if err := t.Call(ctx, "Page.handleJavaScriptDialog", input, nil); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.dialog == dialog {
		p.dialog = nil
		for v := range p.viewers {
			v.signal()
		}
	}
	return nil
}
