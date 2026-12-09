package document

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"unicode/utf16"
)

const MaxInput = 16 << 20
const truncated = "\n\n[Extracted text truncated at document extraction limits.]"
const whitespace = " \t\n\v\f\r\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000\ufeff"

var ErrRejected = errors.New("document rejected")
var excessLines = regexp.MustCompile(`\n(?:[ \t]*\n){2,}`)
var vt = regexp.MustCompile(`(?:\x1b\](?s:.*?)(?:\x07|\x1b\\|\x{9c}))|[\x1b\x{9b}][\[\]()#;?]*(?:\d{1,4}(?:[;:]\d{0,4})*)?[\dA-PR-TZcf-nq-uy=><~]`)

type extraction struct {
	text      strings.Builder
	remaining int
	cut       bool
}

func (e *extraction) add(text string) {
	if e.cut {
		return
	}
	for _, r := range text {
		size := utf16.RuneLen(r)
		if e.remaining < size {
			e.cut = true
			return
		}
		e.remaining -= size
		if r != 0 {
			e.text.WriteRune(r)
		}
		if e.remaining == 0 {
			e.cut = true
			return
		}
	}
}

func fragments(value any) []string {
	switch v := value.(type) {
	case string:
		return []string{v}
	case []any:
		out := make([]string, 0, len(v))
		for _, part := range v {
			if s, ok := part.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func outputText(v any) string { return vt.ReplaceAllString(strings.Join(fragments(v), ""), "") }

func terminalRedraws(text string) string {
	normalized := strings.ReplaceAll(text, "\r\n", "\n")
	if !strings.Contains(normalized, "\r") {
		return text
	}
	lines := strings.Split(normalized, "\n")
	for i, line := range lines {
		if !strings.Contains(line, "\r") {
			continue
		}
		frames := strings.Split(line, "\r")
		var row []uint16
		for _, frame := range slices.Backward(frames) {
			units := utf16.Encode([]rune(frame))
			if len(units) <= len(row) {
				continue
			}
			suffix := units[len(row):]
			if suffix[0] >= 0xdc00 && suffix[0] <= 0xdfff {
				suffix[0] = ' '
			}
			row = append(row, suffix...)
		}
		lines[i] = string(utf16.Decode(row))
	}
	return strings.Join(lines, "\n")
}

func (e *extraction) output(out map[string]any) {
	data, _ := out["data"].(map[string]any)
	plain, hasPlain := data["text/plain"]
	markdown, hasMarkdown := data["text/markdown"]
	if text, ok := out["text"]; ok {
		s := outputText(text)
		if out["output_type"] == "stream" {
			s = terminalRedraws(s)
		}
		e.add(s)
	} else if hasPlain || hasMarkdown {
		s := outputText(plain)
		if hasMarkdown && strings.Trim(strings.ReplaceAll(s, "\x00", ""), whitespace) == "" {
			s = outputText(markdown)
		}
		e.add(s)
	} else if out["output_type"] == "error" {
		e.add(strings.Join(fragments(out["ename"]), ""))
		if v, ok := out["evalue"]; ok {
			e.add(": ")
			e.add(strings.Join(fragments(v), ""))
		}
		e.add("\n")
		for _, line := range fragments(out["traceback"]) {
			e.add(vt.ReplaceAllString(line, ""))
			e.add("\n")
		}
	}
	e.add("\n")
}

func Extract(path, extension string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, MaxInput+1))
	if err != nil {
		return "", err
	}
	if len(b) > MaxInput {
		return truncated, nil
	}
	e := extraction{remaining: 1_000_000}
	switch extension {
	case ".ipynb":
		err = e.notebook(b)
	case ".rtf":
		err = e.rtf(b)
	default:
		return renderArchive(b, extension)
	}
	if err != nil {
		return "", err
	}
	result := strings.Trim(excessLines.ReplaceAllString(e.text.String(), "\n\n"), whitespace)
	if e.cut {
		return result + truncated, nil
	}
	if result == "" {
		return "", ErrRejected
	}
	return result, nil
}
func (e *extraction) notebook(b []byte) error {
	var cells []json.RawMessage
	// Match the case-sensitive JSON keys used by the notebook format.
	var fields map[string]json.RawMessage
	if json.Unmarshal(b, &fields) != nil || json.Unmarshal(fields["cells"], &cells) != nil || cells == nil {
		return ErrRejected
	}
	for i, raw := range cells {
		if i == 10000 {
			e.cut = true
		}
		if e.cut {
			break
		}
		var cell map[string]any
		if json.Unmarshal(raw, &cell) != nil || cell == nil {
			if len(raw) > 0 && raw[0] == '[' {
				cell = map[string]any{}
			} else {
				continue
			}
		}
		kind, _ := cell["cell_type"].(string)
		if kind != "code" && kind != "raw" {
			kind = "markdown"
		}
		e.add(fmt.Sprintf("## Cell %d (%s)\n", i+1, kind))
		for _, s := range fragments(cell["source"]) {
			e.add(s)
		}
		if outs, ok := cell["outputs"].([]any); ok && len(outs) > 0 {
			e.add("\nOutput:\n")
			for _, o := range outs {
				if out, ok := o.(map[string]any); ok {
					e.output(out)
				}
				if e.cut {
					break
				}
			}
		}
		e.add("\n\n")
	}
	return nil
}
