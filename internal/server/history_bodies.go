package server

import (
	"regexp"
	"strings"
)

var reasoningHeading = regexp.MustCompile(`^[\t\n\r ]*(\*\*[^*\r\n]+\*\*)[ \t]*\r?\n`)

func excerptLine(s string, n int) string {
	line := strings.Join(strings.FieldsFunc(s, func(r rune) bool { return strings.ContainsRune(jsWhitespace, r) }), " ")
	if jsLength(line) <= n {
		return line
	}
	return strings.TrimRight(utf16Prefix(line, n-1), jsWhitespace) + "…"
}
func reasoningExcerpt(s string) string {
	match := reasoningHeading.FindStringSubmatch(s)
	if match == nil || jsLength(match[1]) > 200 {
		return excerptLine(s, 200)
	}
	heading := match[1]
	rest := strings.Trim(s[len(match[0]):], jsWhitespace)
	remaining := 200 - jsLength(heading) - 1
	if rest == "" || remaining < 1 {
		return heading
	}
	return heading + "\n" + excerptLine(rest, remaining)
}
func compactHistoryBody(item object, kind string) {
	switch kind {
	case "checkpoint":
		files := providerRows(item["files"])
		if len(files) == 0 {
			return
		}
		if item["filesTotal"] == nil {
			a, d := 0.0, 0.0
			for _, f := range files {
				a += queueNumber(f, "additions")
				d += queueNumber(f, "deletions")
			}
			item["filesTotal"] = object{"count": len(files), "additions": a, "deletions": d}
		}
		item["files"] = []any{}
		if item["type"] == "checkpoint" {
			item["filesOmitted"] = true
		}
	case "reasoning", "subagent":
		switch item["status"] {
		case "completed", "failed", "cancelled", "interrupted":
		default:
			return
		}
		if kind == "reasoning" {
			text := rawString(item, "text")
			if item["streaming"] != true && jsLength(text) > 240 {
				preview := reasoningExcerpt(text)
				item["text"] = preview
				if preview != "" {
					item["textOmitted"] = true
				}
			}
			return
		}
		prompt, result := rawString(item, "prompt"), rawString(item, "result")
		if prompt != "" && strings.Trim(rawString(item, "title"), jsWhitespace) != "" && (strings.Trim(result, jsWhitespace) != "" || strings.Trim(rawString(item, "progress"), jsWhitespace) != "") {
			item["prompt"], item["promptOmitted"] = "", true
		} else if jsLength(prompt) > 280 {
			item["prompt"], item["promptOmitted"] = excerptLine(prompt, 280), true
		}
		if item["status"] != "failed" && jsLength(result) > 320 {
			item["result"], item["resultOmitted"] = excerptLine(result, 320), true
		}
	}
}
func compactHistoryBodies(records object, visible string) {
	for _, row := range providerRows(records[visible]) {
		item := asObject(row["item"])
		compactHistoryBody(item, rawString(item, "type"))
	}
	for _, item := range providerRows(records["turnItems"]) {
		compactHistoryBody(item, rawString(item, "type"))
	}
	for _, item := range providerRows(records["subagents"]) {
		compactHistoryBody(item, "subagent")
	}
	for _, item := range providerRows(records["checkpoints"]) {
		compactHistoryBody(item, "checkpoint")
	}
}
