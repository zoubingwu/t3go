package server

import (
	"cmp"
	"fmt"
	"strings"
)

func (s *claudeTextStream) toolBlocks(frame object) error {
	blocks := arrayField(asObject(frame["message"]), "content")
	var results []object
	for _, v := range blocks {
		block := asObject(v)
		switch block["type"] {
		case "tool_use":
			if frame["type"] == "assistant" {
				if err := s.startTool(rawString(block, "id"), rawString(block, "name"), asObject(block["input"])); err != nil {
					return err
				}
			}
		case "tool_result":
			results = append(results, block)
		}
	}
	var structured any
	if frame["type"] == "user" && len(results) == 1 {
		structured = frame["tool_use_result"]
	}
	for _, result := range results {
		if err := s.finishTool(result, structured); err != nil {
			return err
		}
	}
	return nil
}

func (s *claudeTextStream) startTool(id, name string, input object) error {
	if _, seen := s.tools[id]; seen || id == "" {
		return nil
	}
	var details object
	path := cmp.Or(rawString(input, "file_path"), rawString(input, "notebook_path"), rawString(input, "path"), rawString(input, "filename"), rawString(input, "fileName"))
	switch strings.ToLower(name) {
	case "bash":
		command := cmp.Or(rawString(input, "command"), rawString(input, "cmd"), rawString(input, "script"), name+": "+jsJSON(input))
		details = object{"type": "command_execution", "input": command}
	case "edit", "write", "multiedit", "notebookedit":
		details = object{"type": "file_change", "fileName": cmp.Or(path, name+" result")}
	case "glob", "grep", "ls":
		details = object{"type": "dynamic_tool", "toolName": name, "input": input}
		if title := claudeSearchTitle(input); title != "" {
			details["title"] = title
		}
	case "read":
		details = object{"type": "dynamic_tool", "toolName": name, "input": input}
		if path = strings.TrimSpace(path); path != "" {
			details["title"] = "Read " + path
			if len(path) <= 4096 && !strings.ContainsAny(path, "\r\n") && previewImage(path) {
				details["viewedImagePath"] = path
			}
		}
	default:
		return nil
	}
	s.tools[id] = details
	return s.turn.projectTool(id, "running", details, "")
}

func claudeSearchTitle(input object) string {
	field := func(keys ...string) string {
		for _, k := range keys {
			if v := str(input, k); v != "" {
				return v
			}
		}
		return ""
	}
	query := field("pattern", "query", "searchTerm", "regex", "grep", "needle")
	glob := field("glob", "globPattern", "glob_pattern", "include", "filePattern", "file_pattern")
	path := field("path", "target_directory", "targetDirectory", "directory", "cwd", "root")
	var target string
	for _, part := range strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '\\' }) {
		if part != "." {
			target = part
		}
	}
	title := "Searched"
	if query != "" {
		title += " " + query
	} else if glob != "" {
		title += " files " + glob
	} else if target == "" {
		return ""
	}
	if target != "" {
		title += " in " + target
	}
	return title
}

func (s *claudeTextStream) finishTool(result object, structured any) error {
	id := rawString(result, "tool_use_id")
	details := s.tools[id]
	if details == nil {
		return nil
	}
	value := structured
	if value == nil {
		value = result["content"]
	}
	switch details["type"] {
	case "command_execution":
		if text := claudeShellOutput(value, result["content"]); text != "" {
			details["output"] = text
		}
	case "file_change":
		if text := claudeEditPatch(value); text != "" {
			details["diffStr"] = text
		}
	case "dynamic_tool":
		if value != nil {
			details["output"] = value
		}
	}
	status := "completed"
	if result["is_error"] == true {
		status = "failed"
	}
	// The SDK can replay the tool_use snapshot after the permission callback.
	s.tools[id] = nil
	return s.turn.projectTool(id, status, details, "")
}

func claudeOutputText(v any) string {
	if v == nil {
		return ""
	}
	if text, ok := v.(string); ok {
		return text
	}
	return jsJSON(v)
}

func claudeShellOutput(value, fallback any) string {
	output := asObject(value)
	stdout, hasOut := output["stdout"].(string)
	stderr, hasErr := output["stderr"].(string)
	if !hasOut && !hasErr {
		return claudeOutputText(value)
	}
	if strings.TrimSpace(stdout) == "" {
		stdout = ""
	}
	if strings.TrimSpace(stderr) == "" {
		stderr = ""
	}
	if stdout != "" && stderr != "" && !strings.HasSuffix(stdout, "\n") {
		stdout += "\n"
	}
	if stdout != "" || stderr != "" {
		return stdout + stderr
	}
	if blocks, ok := fallback.([]any); ok {
		var texts []string
		for _, v := range blocks {
			if b := asObject(v); b["type"] == "text" {
				texts = append(texts, rawString(b, "text"))
			}
		}
		return strings.Join(texts, "\n")
	}
	return claudeOutputText(fallback)
}

func claudeEditPatch(value any) string {
	result := asObject(value)
	path, ok := result["filePath"].(string)
	hunks, hasPatch := result["structuredPatch"].([]any)
	if !ok || !hasPatch {
		return claudeOutputText(value)
	}
	name := quotePatchPath(path)
	var patch strings.Builder
	if len(hunks) == 0 {
		content := rawString(result, "content")
		if result["type"] != "create" || content == "" {
			return ""
		}
		lines := strings.Split(strings.TrimSuffix(content, "\n"), "\n")
		fmt.Fprintf(&patch, "--- /dev/null\n+++ %s\n@@ -0,0 +1,%d @@\n", name, len(lines))
		for _, line := range lines {
			fmt.Fprintf(&patch, "+%s\n", line)
		}
		if !strings.HasSuffix(content, "\n") {
			patch.WriteString("\\ No newline at end of file\n")
		}
		return patch.String()
	}
	fmt.Fprintf(&patch, "--- %s\n+++ %s\n", name, name)
	for _, raw := range hunks {
		h := asObject(raw)
		old, oldCount := int(queueNumber(h, "oldStart")), int(queueNumber(h, "oldLines"))
		next, newCount := int(queueNumber(h, "newStart")), int(queueNumber(h, "newLines"))
		if oldCount == 0 {
			old--
		}
		if newCount == 0 {
			next--
		}
		fmt.Fprintf(&patch, "@@ -%d,%d +%d,%d @@\n", old, oldCount, next, newCount)
		for _, line := range arrayField(h, "lines") {
			fmt.Fprintln(&patch, line)
		}
	}
	return patch.String()
}
