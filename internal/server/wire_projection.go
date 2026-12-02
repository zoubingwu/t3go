package server

import (
	"encoding/json"
	"maps"
	"math"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

const truncationMarker = "\n… output truncated for transport"

func truncateWire(s string, n int) string {
	if len(s) <= n {
		return s
	}
	end := n - len(truncationMarker)
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return strings.TrimSuffix(s[:end], "�") + truncationMarker
}

func utf16Prefix(s string, n int) string {
	for i, r := range s {
		n--
		if r > 0xffff {
			n--
		}
		if n < 0 {
			return s[:i]
		}
	}
	return s
}

var failedCommand = regexp.MustCompile(`(?i)file not found|no files found|enoent|no such file|commandnotfoundexception|command not found|is not recognized as the name of a cmdlet|a parameter cannot be found that matches parameter name|exit(?:ed)? with exit code\s+[1-9]\d*|exit code\s*[:\s]\s*[1-9]\d*\b`)

func commandFailure(item object, output string) bool {
	if n, ok := item["exitCode"].(float64); ok {
		return n != 0
	}
	text := strings.ToLower(utf16Prefix(output, 32768))
	return item["outputIndicatesFailure"] == true || failedCommand.MatchString(text) || (strings.Contains(text, "cannot find path") && strings.Contains(text, "because it does not exist")) || (strings.Contains(text, "is not recognized") && strings.Contains(text, "the term '"))
}

func capCheckpoint(item object) object {
	files, _ := item["files"].([]any)
	if len(files) <= 200 || item["filesTotal"] != nil {
		return item
	}
	var additions, deletions float64
	for _, file := range files {
		f, _ := file.(object)
		a, _ := f["additions"].(float64)
		d, _ := f["deletions"].(float64)
		additions += a
		deletions += d
	}
	out := maps.Clone(item)
	out["files"] = files[:200]
	out["filesTotal"] = object{"count": len(files), "additions": additions, "deletions": deletions}
	return out
}

func summarizeDynamic(value any) any {
	if jsJSONBytes(value) <= 16384 {
		return value
	}
	s, ok := value.(string)
	if !ok {
		raw, _ := json.Marshal(value)
		s, _ = legacyJSONStringify(raw)
	}
	s = strings.TrimLeft(s, jsWhitespace)
	if s == "" {
		s = "Large tool output"
	}
	line, _, _ := strings.Cut(s, "\n")
	s = strings.Join(strings.FieldsFunc(line, func(r rune) bool { return strings.ContainsRune(jsWhitespace, r) }), " ")
	if jsLength(s) > 160 {
		s = strings.TrimRight(utf16Prefix(s, 159), jsWhitespace) + "…"
	}
	return object{"summary": s, "truncated": true}
}

type toolBudget struct {
	bytes, nodes int
	exceeded     bool
}

func (b *toolBudget) unpack(value any, depth int) (object, bool) {
	b.nodes--
	if depth > 4 || b.nodes < 0 {
		b.exceeded = true
		return nil, false
	}
	switch v := value.(type) {
	case string:
		b.bytes -= len(v)
		if b.bytes < 0 {
			b.exceeded = true
			return nil, false
		}
		var parsed any
		if json.Unmarshal([]byte(v), &parsed) == nil {
			return b.unpack(parsed, depth+1)
		}
	case []any:
		if len(v) > 32 {
			b.exceeded = true
			return nil, false
		}
		var data object
		failed := false
		for _, x := range v {
			block, _ := x.(object)
			t := block["text"]
			if m, ok := t.(object); ok && m["text"] != nil {
				t = m["text"]
			}
			d, f := b.unpack(t, depth+1)
			if data == nil {
				data = d
			}
			failed = failed || f
			if b.exceeded {
				break
			}
		}
		return data, failed
	case object:
		failed := v["isError"] == true || v["is_error"] == true || v["_tag"] == "OrchestratorMcpFailure" || v["error"] != nil
		content := v["structuredContent"]
		if content == nil {
			content = v["content"]
		}
		if content == nil {
			if _, suffix, ok := strings.Cut(rawString(v, "output"), "\nCommand output:\n"); ok {
				content = suffix
			}
		}
		if content != nil {
			d, f := b.unpack(content, depth+1)
			return d, failed || f
		}
		return v, failed
	}
	return nil, false
}
func boundedToolID(value any) bool {
	s, ok := value.(string)
	return ok && jsLength(s) <= 256 && strings.Trim(s, jsWhitespace) != ""
}
func compactToolOutput(value any) object {
	b := toolBudget{bytes: 16384, nodes: 128}
	d, failed := b.unpack(value, 0)
	out := object{}
	if failed {
		out["isError"] = true
	}
	if b.exceeded {
		return out
	}
	for _, k := range []string{"threadId", "messageId", "taskId", "scheduledTaskId"} {
		if boundedToolID(d[k]) {
			out[k] = d[k]
		}
	}
	if d["status"] == "rolled_back" {
		out["status"] = d["status"]
	}
	for _, k := range []string{"linkedCount", "unlinkedCount"} {
		if n, ok := d[k].(float64); ok && n == math.Trunc(n) && math.Abs(n) <= 9007199254740991 {
			out[k] = n
		}
	}
	if b, ok := d["created"].(bool); ok {
		out["created"] = b
	}
	switch d["state"] {
	case "open", "closed", "merged":
		out["state"] = d["state"]
	}
	if s := rawString(d, "sentMessage"); strings.Trim(s, jsWhitespace) != "" && jsLength(s) <= 4000 {
		out["sentMessage"] = s
	}
	if t, ok := d["thread"].(object); ok && boundedToolID(t["threadId"]) {
		out["thread"] = object{"threadId": t["threadId"]}
	}
	for _, key := range []string{"guides", "checks", "threads"} {
		values, ok := d[key].([]any)
		if !ok {
			continue
		}
		result := []object{}
		valid := len(values) <= 100
		for _, v := range values {
			if !valid {
				break
			}
			m, _ := v.(object)
			entry := object{}
			switch key {
			case "guides":
				switch m["outcome"] {
				case "started", "running", "failed":
					entry["outcome"] = m["outcome"]
				}
			case "checks":
				if b, ok := m["rerun"].(bool); ok {
					entry["rerun"] = b
				}
			case "threads":
				if boundedToolID(m["threadId"]) {
					entry["threadId"] = m["threadId"]
				}
				if m["status"] == "rolled_back" {
					entry["status"] = m["status"]
				}
			}
			valid = len(entry) > 0
			result = append(result, entry)
		}
		if valid {
			out[key] = result
		} else if key == "threads" {
			delete(out, "threadId")
			delete(out, "status")
		}
	}
	if card := htmlReference(d["htmlRender"]); card != nil {
		out["htmlRender"] = card
	}
	app := appReference(d["t3McpApp"])
	if app != nil {
		out["t3McpApp"] = app
	}
	if jsJSONBytes(out) > 8192 {
		for _, key := range []string{"threads", "threadId", "status", "guides", "checks"} {
			delete(out, key)
		}
	}
	if app != nil && jsJSONBytes(out) > 8192 {
		delete(app, "csp")
	}
	if jsJSONBytes(out) > 8192 {
		delete(out, "t3McpApp")
	}
	return out
}

func hasToolValue(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case string:
		return strings.Trim(x, jsWhitespace) != ""
	case []any:
		return len(x) > 0
	case object:
		return len(x) > 0
	}
	return true
}

func wireItem(item object) object {
	switch item["type"] {
	case "checkpoint":
		return capCheckpoint(item)
	case "handoff":
		out := maps.Clone(item)
		delete(out, "summary")
		return out
	case "command_execution":
		out := maps.Clone(item)
		output := rawString(item, "output")
		delete(out, "output")
		if strings.Trim(output, jsWhitespace) != "" {
			out["outputOmitted"] = true
		}
		if commandFailure(item, output) {
			out["outputIndicatesFailure"] = true
		}
		return out
	case "file_change":
		out := maps.Clone(item)
		delete(out, "oldStr")
		delete(out, "newStr")
		delete(out, "diffStr")
		if s := rawString(item, "diffStr"); item["status"] == "failed" && strings.Trim(s, jsWhitespace) != "" {
			out["diffStr"] = truncateWire(s, 32768)
		}
		return out
	case "subagent":
		out := maps.Clone(item)
		for _, key := range []string{"prompt", "progress", "result"} {
			if s, ok := item[key].(string); ok {
				out[key] = truncateWire(s, 32768)
			}
		}
		return out
	case "dynamic_tool":
		out := maps.Clone(item)
		delete(out, "output")
		if input, ok := item["input"]; ok {
			out["input"] = summarizeDynamic(input)
		}
		if compact := compactToolOutput(item["output"]); len(compact) > 0 {
			out["output"] = compact
		}
		if hasToolValue(item["output"]) {
			out["outputOmitted"] = true
		}
		return out
	}
	return item
}

func wireProjection(p object) {
	for i, item := range p["turnItems"].([]object) {
		p["turnItems"].([]object)[i] = wireItem(item)
	}
	for _, r := range p["visibleTurnItems"].([]object) {
		r["item"] = wireItem(r["item"].(object))
	}
	for i, c := range p["checkpoints"].([]object) {
		p["checkpoints"].([]object)[i] = capCheckpoint(c)
	}
	for _, h := range p["contextHandoffs"].([]object) {
		wireHandoff(h)
	}
}

func wireHandoff(h object) {
	delete(h, "history")
	delete(h, "delivery")
	h["summaryText"] = ""
}

func htmlReference(value any) object {
	m, ok := value.(object)
	if !ok {
		return nil
	}
	id := rawString(m, "attachmentId")
	title, ok := m["title"].(string)
	h, hOK := m["height"].(float64)
	if id == "" || jsLength(id) > 256 || !ok || !hOK {
		return nil
	}
	title = utf16Prefix(strings.Trim(title, jsWhitespace), 200)
	if title == "" {
		title = "HTML"
	}
	height := func(n float64) float64 { return max(80, min(2000, math.Floor(n+0.5))) }
	out := object{"attachmentId": id, "title": title, "height": height(h)}
	measured, _ := m["heights"].([]any)
	if len(measured) == 0 || len(measured) > 24 {
		return out
	}
	sizes := make([][2]float64, 0, len(measured))
	for _, v := range measured {
		pair, ok := v.([]any)
		if !ok || len(pair) != 2 {
			return out
		}
		w, ok := pair[0].(float64)
		h, hOK := pair[1].(float64)
		if !ok || !hOK || w != math.Trunc(w) || w < 1 || w > 10000 {
			return out
		}
		sizes = append(sizes, [2]float64{w, height(h)})
	}
	slices.SortStableFunc(sizes, func(a, b [2]float64) int { return int(a[0] - b[0]) })
	out["heights"] = sizes
	return out
}

var appDomain = regexp.MustCompile(`(?i)^(?:https?|wss?)://(?:\*\.)?[a-z0-9-]+(?:\.[a-z0-9-]+)*(?::[0-9]{1,5})?$`)

func appReference(value any) object {
	m, ok := value.(object)
	if !ok {
		return nil
	}
	out := object{}
	for _, k := range []string{"server", "tool", "attachmentId"} {
		if !boundedToolID(m[k]) {
			return nil
		}
		out[k] = m[k]
	}
	uri := rawString(m, "resourceUri")
	if !strings.HasPrefix(uri, "ui://") || jsLength(uri) > 4096 {
		return nil
	}
	out["resourceUri"] = uri
	if border, ok := m["prefersBorder"].(bool); ok {
		out["prefersBorder"] = border
	}
	permissions, _ := m["permissions"].(object)
	allow := object{}
	for _, k := range []string{"camera", "microphone", "geolocation", "clipboardWrite"} {
		switch permissions[k].(type) {
		case object, []any:
			allow[k] = object{}
		}
	}
	if len(allow) > 0 {
		out["permissions"] = allow
	}
	config, _ := m["csp"].(object)
	csp := object{}
	for _, k := range []string{"connectDomains", "resourceDomains", "frameDomains", "baseUriDomains"} {
		entries, _ := config[k].([]any)
		domains := []any{}
		for _, v := range entries {
			s, ok := v.(string)
			if ok && len(s) <= 256 && appDomain.MatchString(s) {
				domains = append(domains, s)
				if len(domains) == 32 {
					break
				}
			}
		}
		if len(domains) > 0 {
			csp[k] = domains
		}
	}
	if len(csp) > 0 {
		out["csp"] = csp
	}
	return out
}
