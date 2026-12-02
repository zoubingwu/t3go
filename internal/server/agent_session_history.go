package server

import (
	"cmp"
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"unicode/utf16"
)

type cliMessage struct {
	role, text, at string
	response       bool
}
type cliHistory struct {
	title, model string
	messages     []cliMessage
	omitted      int
}

var cliPreamble = regexp.MustCompile(`(?s)^\s*(?:<(environment_context|user_instructions|INSTRUCTIONS|recommended_plugins)(?:\s[^>]*)?>.*?</(?:environment_context|user_instructions|INSTRUCTIONS|recommended_plugins)>|# AGENTS\.md instructions[^\n]*|## My request for Codex:)`)
var claudeSessionID = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func cliText(v any) string {
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	var parts []string
	for _, block := range providerRows(v) {
		switch block["type"] {
		case "text", "input_text", "output_text":
			if text := strings.TrimSpace(rawString(block, "text")); text != "" {
				parts = append(parts, text)
			}
		}
	}
	return strings.Join(parts, "\n")
}
func cliTitle(text string) string {
	for {
		loc := cliPreamble.FindStringIndex(text)
		if loc == nil {
			break
		}
		text = text[loc[1]:]
	}
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	u := utf16.Encode([]rune(line))
	if len(u) > 100 {
		u = u[:100]
		if u[99] >= 0xd800 && u[99] <= 0xdbff {
			u = u[:99]
		}
	}
	return strings.TrimSpace(string(utf16.Decode(u)))
}

func (f cliTranscript) history(ctx context.Context) (cliHistory, error) {
	h := cliHistory{}
	fallback := iso(f.info.ModTime())
	var aiTitle, customTitle string
	canonical := map[string]bool{}
	memory := 0
	err := readCLIRecords(ctx, f.path, f.info, 4<<30, func(r object) bool {
		p := asObject(r["payload"])
		var role, text string
		response := false
		if f.driver == "claudeAgent" {
			if r["isSidechain"] == true || r["isMeta"] == true || r["isCompactSummary"] == true {
				return true
			}
			if t, ok := r["customTitle"].(string); ok {
				customTitle = strings.TrimSpace(t)
			}
			if t := rawString(r, "aiTitle"); t != "" {
				aiTitle = t
			}
			msg := asObject(r["message"])
			if m := rawString(msg, "model"); m != "" && m != "<synthetic>" {
				h.model = m
			}
			role = rawString(r, "type")
			text = cliText(msg["content"])
		} else {
			switch r["type"] {
			case "turn_context":
				h.model = cmp.Or(rawString(p, "model"), h.model)
			case "event_msg":
				if p["type"] == "user_message" {
					role, text = "user", rawString(p, "message")
					canonical[strings.TrimSpace(text)] = true
					for i := len(h.messages) - 1; i >= 0 && h.messages[i].role == "user"; i-- {
						if h.messages[i].response && h.messages[i].text == strings.TrimSpace(text) {
							memory -= len(h.messages[i].text)
							h.messages = slices.Delete(h.messages, i, i+1)
							break
						}
					}
				}
			case "response_item":
				if p["type"] == "message" {
					role, text = rawString(p, "role"), cliText(p["content"])
					response = role == "user"
					if response && canonical[text] {
						return true
					}
				}
			}
		}
		if role != "user" && role != "assistant" || strings.TrimSpace(text) == "" {
			return true
		}
		if role == "assistant" {
			clear(canonical)
		} else if h.title == "" {
			h.title = cliTitle(text)
		}
		h.messages = append(h.messages, cliMessage{role, text, legacyDate(r["timestamp"], fallback), response})
		memory += len(text)
		if len(h.messages) > 200 {
			drop := 0
			if h.messages[0].role == "user" {
				drop = 1
			}
			memory -= len(h.messages[drop].text)
			h.messages = slices.Delete(h.messages, drop, drop+1)
			h.omitted++
		}
		return memory <= 32<<20
	})
	if err != nil {
		return h, err
	}
	if memory > 32<<20 || f.id == "" || f.driver == "claudeAgent" && !claudeSessionID.MatchString(f.id) || !slices.ContainsFunc(h.messages, func(m cliMessage) bool { return m.role == "user" }) {
		return h, errors.New("unresumable transcript")
	}
	h.title = cmp.Or(f.name, customTitle, aiTitle, h.title, "Imported thread")
	if h.model == "" {
		if f.driver == "codex" {
			h.model = "gpt-6-astra"
		} else {
			h.model = "claude-opus-5-5"
		}
	}
	return h, nil
}
