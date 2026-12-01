package server

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/text/encoding/unicode"
)

var nativeChildID = regexp.MustCompile("^[A-Za-z0-9-]{1,64}$")

// Antigravity names a particular session's file. Even links inside the profile
// can point into another session, so check every component and the open file.
func nativeProfileEntry(root *os.Root, rel string, directory bool) (os.FileInfo, bool) {
	if !filepath.IsLocal(rel) {
		return nil, false
	}
	var entry os.FileInfo
	current := ""
	parts := strings.Split(filepath.Clean(rel), string(os.PathSeparator))
	for i, part := range parts {
		current = filepath.Join(current, part)
		var err error
		entry, err = root.Lstat(current)
		if err != nil || entry.Mode()&os.ModeSymlink != 0 {
			return nil, false
		}
		if i < len(parts)-1 || directory {
			if !entry.IsDir() {
				return nil, false
			}
		} else if !entry.Mode().IsRegular() {
			return nil, false
		}
	}
	return entry, true
}
func openNativeEntry(root *os.Root, rel string, directory bool) (*os.File, error) {
	before, ok := nativeProfileEntry(root, rel, directory)
	if !ok {
		return nil, os.ErrNotExist
	}
	f, err := root.OpenFile(rel, os.O_RDONLY|nonblockFlag|nofollowFlag, 0)
	if err != nil {
		return nil, err
	}
	current, err := f.Stat()
	if err != nil || !os.SameFile(before, current) {
		f.Close()
		return nil, os.ErrNotExist
	}
	return f, nil
}

func nativeSystemPath(id string, parts ...string) string {
	return filepath.Join("antigravity-acp", "brain", id, ".system_generated", filepath.Join(parts...))
}

func (child nativeChild) transcript(root *os.Root, limit int) (any, bool) {
	path := nativeSystemPath(child.id, "logs", "transcript.jsonl")
	if child.logURI != nil {
		u, err := url.Parse(*child.logURI)
		if err != nil || u.Scheme != "file" || u.Host != "" && !strings.EqualFold(u.Host, "localhost") || strings.Contains(strings.ToLower(u.EscapedPath()), "%2f") {
			return nil, false
		}
		resolved, err := filepath.EvalSymlinks(filepath.FromSlash(u.Path))
		if err != nil || resolved != filepath.Join(root.Name(), path) {
			return nil, false
		}
	}
	file, err := openNativeEntry(root, path, false)
	if err != nil {
		return nil, false
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, false
	}
	start := max(0, info.Size()-int64(limit))
	offset := max(0, start-1)
	data, err := io.ReadAll(io.NewSectionReader(file, offset, info.Size()-offset))
	if err != nil {
		return nil, false
	}
	if start > 0 {
		_, tail, ok := bytes.Cut(data, []byte{'\n'})
		if !ok {
			return []object{}, true
		}
		data = tail
	}
	data, _ = unicode.UTF8.NewDecoder().Bytes(data)
	steps := []object{}
	for line := range bytes.SplitSeq(data, []byte{'\n'}) {
		if step := nativeTranscriptStep(line, child.prompt); step != nil {
			steps = append(steps, step)
		}
	}
	return steps, start > 0
}

func optionalNativeStrings(o object, fields ...string) bool {
	for _, k := range fields {
		if v, ok := o[k]; ok {
			if _, ok := v.(string); !ok {
				return false
			}
		}
	}
	return true
}
func childText(s string, limit int) string {
	if jsLength(s) <= limit {
		return s
	}
	return utf16Prefix(s, limit) + "…"
}
func nativeTranscriptStep(line []byte, prompt string) object {
	var step object
	if json.Unmarshal(line, &step) != nil {
		return nil
	}
	index, ok := step["step_index"].(float64)
	kind, hasType := step["type"].(string)
	if !ok || index < 0 || index > 9007199254740991 || index != math.Trunc(index) || !hasType || !optionalNativeStrings(step, "source", "status", "created_at", "thinking", "content", "error") {
		return nil
	}
	prompt = strings.Trim(prompt, jsWhitespace)
	if index == 0 && kind == "SYSTEM_MESSAGE" && prompt != "" && strings.Contains(rawString(step, "content"), prompt) {
		return nil
	}
	calls := []object{}
	if _, ok := step["tool_calls"]; ok {
		var wire struct {
			Calls []map[string]json.RawMessage `json:"tool_calls"`
		}
		if json.Unmarshal(line, &wire) != nil || wire.Calls == nil {
			return nil
		}
		for _, call := range wire.Calls {
			var name string
			if len(call["name"]) == 0 || call["name"][0] != '"' || json.Unmarshal(call["name"], &name) != nil {
				return nil
			}
			calls = append(calls, object{"name": name, "input": childText(nativeToolArgs(call["args"]), 1000)})
		}
	}
	text := step["content"]
	if text == nil {
		text = step["error"]
	}
	if s, ok := text.(string); ok {
		text = childText(s, 4000)
	}
	return object{"index": index, "type": kind, "status": step["status"], "text": text, "toolCalls": calls}
}

// Each argument value may itself be JSON text. Preserve object insertion order
// and JavaScript number formatting when showing the arguments to the client.
func nativeToolArgs(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return "{}"
	}
	if raw[0] != '{' && raw[0] != '[' {
		s, _ := legacyJSONStringify(raw)
		return s
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.Token()
	var fields []string
	for d.More() {
		key := strconv.Itoa(len(fields))
		if raw[0] == '{' {
			tok, _ := d.Token()
			key = tok.(string)
		}
		var value json.RawMessage
		if d.Decode(&value) != nil {
			return "{}"
		}
		if len(value) > 0 && value[0] == '"' {
			var s string
			if json.Unmarshal(value, &s) == nil && json.Valid([]byte(s)) {
				value = []byte(s)
			}
		}
		fields = append(fields, jsonValue(key)+":"+string(value))
	}
	s, _ := legacyJSONStringify([]byte("{" + strings.Join(fields, ",") + "}"))
	return s
}
