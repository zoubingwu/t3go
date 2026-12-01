package server

import (
	"regexp"
	"strings"
)

var (
	mergeFence  = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})(.*)$")
	agentFooter = regexp.MustCompile("(?i)^(?:🤖[" + jsWhitespace + "]*)?generated (?:with|by)[" + jsWhitespace + "]+(?:claude(?: code)?|codex|cursor|github copilot|copilot|opencode|grok|antigravity)[.!]?$")
	agentLink   = regexp.MustCompile("(?i)\\[([^\\[\\]\\r\\n]+)\\]\\(https://(?:claude\\.ai|claude\\.com|www\\.anthropic\\.com|chatgpt\\.com|openai\\.com|cursor\\.com|github\\.com|opencode\\.ai|x\\.ai|antigravity\\.google)(?:/[^" + jsWhitespace + ")\\[\\]]*)?\\)")
)

func isAgentCredit(text string) bool {
	if len(text) > 1 && (text[0] == '-' || text[0] == '*') {
		if v := strings.TrimLeft(text[1:], jsWhitespace); len(v) < len(text)-1 {
			text = v
		}
	}
	lower := strings.ToLower(text)
	if strings.HasPrefix(lower, "co-authored-by:") && strings.HasSuffix(lower, ">") {
		at := strings.LastIndexByte(lower, '<')
		if at >= len("co-authored-by:") {
			switch lower[at+1 : len(lower)-1] {
			case "noreply@anthropic.com", "claude@anthropic.com", "noreply@openai.com", "codex@openai.com", "cursoragent@cursor.com", "copilot@github.com":
				return true
			case "noreply@github.com":
				name := strings.Trim(lower[len("co-authored-by:"):at], jsWhitespace)
				return name == "github copilot" || name == "copilot"
			}
		}
	}
	return agentFooter.MatchString(agentLink.ReplaceAllString(text, "$1"))
}

func removeAgentCredits(body string) string {
	lines := strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	kept := lines[:0]
	fence := ""
	for _, line := range lines {
		switch {
		case strings.HasPrefix(line, "    "), strings.HasPrefix(line, "\t"):
		case mergeFence.MatchString(line):
			parts := mergeFence.FindStringSubmatch(line)
			marker, rest := parts[1], parts[2]
			if fence == "" && (marker[0] == '~' || !strings.Contains(rest, "`")) {
				fence = marker
			} else if fence != "" && strings.HasPrefix(marker, fence) && strings.Trim(rest, " \t") == "" {
				fence = ""
			}
		case fence == "" && isAgentCredit(strings.Trim(line, jsWhitespace)):
			continue
		}
		kept = append(kept, line)
	}
	if len(kept) == len(lines) {
		return body
	}
	for len(kept) > 1 && strings.Trim(kept[len(kept)-1], " \t") == "" {
		kept = kept[:len(kept)-1]
	}
	sep := "\n"
	if strings.Contains(body, "\r\n") {
		sep = "\r\n"
	}
	return strings.Join(kept, sep)
}
