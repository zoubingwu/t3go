package server

import (
	"slices"
	"strings"
	"unicode/utf16"
)

const titleTruncated = "\n[Content truncated]\n"

func limitTitleMessage(text string, budget int) string {
	if jsLength(text) <= budget {
		return text
	}
	available := budget - len(titleTruncated)
	if available <= 0 {
		return ""
	}
	units := unitsOf(text)
	tail := len(units) - available/2
	if tail < len(units) && units[tail] >= 0xdc00 && units[tail] <= 0xdfff {
		tail++
	}
	return utf16Prefix(text, (available+1)/2) + titleTruncated + string(utf16.Decode(units[tail:]))
}

type titleSection struct {
	role, prefix, body, selected string
	files                        []object
}

func conversationTitleContext(rows []object, phase string) (string, []object) {
	sections := make([]titleSection, 0, len(rows))
	for _, row := range rows {
		body := rawString(row, "text")
		if body == findPlaceholder || strings.EqualFold(strings.TrimSpace(strings.TrimSuffix(body, findPlaceholder)), "Ultrathink:") && strings.HasSuffix(body, findPlaceholder) {
			body = ""
		}
		files := providerRows(row["attachments"])
		if phase == "initial" {
			return limitTitleMessage(body, 8000), files
		}
		body = strings.TrimSpace(readableMessage(body))
		if len(files) > 0 {
			names := make([]string, len(files))
			for i, f := range files {
				names[i] = rawString(f, "name")
			}
			body = strings.TrimSpace(body + "\n[Attachments: " + strings.Join(names, ", ") + "]")
		}
		if body == "" {
			continue
		}
		role := rawString(row, "role")
		sections = append(sections, titleSection{role: role, prefix: strings.ToUpper(role) + ":\n", body: body, files: files})
	}
	const omitted = "[Earlier content truncated]\n\n"
	remaining := 8000 - len(omitted)
	add := func(s *titleSection, budget int) {
		limit := min(budget, remaining) - len(s.prefix) - 2
		if s.selected != "" || limit <= len(titleTruncated) {
			return
		}
		s.selected = s.prefix + limitTitleMessage(s.body, limit)
		remaining -= jsLength(s.selected) + 2
	}
	var first object
	for i := range sections {
		s := &sections[i]
		if s.role == "user" {
			add(s, 2000)
			if len(s.files) > 0 {
				first = s.files[0]
			}
			break
		}
	}
	for _, role := range []string{"user", "assistant"} {
		for i := len(sections) - 1; i >= 0; i-- {
			if sections[i].role != role {
				continue
			}
			budget := 2000
			if role == "user" {
				budget = min(budget, remaining-2000)
			}
			add(&sections[i], budget)
		}
	}
	for _, role := range []string{"user", "assistant"} {
		for i := len(sections) - 1; i >= 0; i-- {
			s := &sections[i]
			if s.role != role || s.selected == "" {
				continue
			}
			prior := jsLength(s.selected)
			s.selected = s.prefix + limitTitleMessage(s.body, prior+remaining-len(s.prefix))
			remaining += prior - jsLength(s.selected)
		}
	}
	var texts []string
	var files []object
	truncated := false
	for _, s := range sections {
		truncated = truncated || s.selected != s.prefix+s.body
		if s.selected != "" {
			texts = append(texts, s.selected)
			files = append(files, s.files...)
		}
	}
	message := strings.Join(texts, "\n\n")
	if truncated {
		message = omitted + message
	}
	if first != nil {
		files = slices.DeleteFunc(files, func(f object) bool { return f["id"] == first["id"] })
		return message, append([]object{first}, files[max(0, len(files)-3):]...)
	}
	return message, files[max(0, len(files)-4):]
}
