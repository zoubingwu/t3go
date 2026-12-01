package server

import (
	"encoding/json"
	"fmt"
	"iter"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"golang.org/x/text/language"
	"golang.org/x/text/message"
)

func quotePatchPath(path string) string {
	const controls = "\a\b\t\n\v\f\r"
	if !strings.ContainsFunc(path, func(r rune) bool { return r < 32 || r == 127 || r == '"' || r == '\\' }) {
		return path
	}
	var out strings.Builder
	out.WriteByte('"')
	for _, r := range path {
		switch {
		case strings.ContainsRune(controls, r):
			out.WriteByte('\\')
			out.WriteByte("abtnvfr"[strings.IndexRune(controls, r)])
		case r == '"' || r == '\\':
			out.WriteByte('\\')
			out.WriteRune(r)
		case r < 32 || r == 127:
			fmt.Fprintf(&out, "\\%03o", r)
		default:
			out.WriteRune(r)
		}
	}
	out.WriteByte('"')
	return out.String()
}

func unquotePatchPath(path string) string {
	if len(path) >= 2 && path[0] == '"' && path[len(path)-1] == '"' {
		path = path[1 : len(path)-1]
	}
	if !strings.Contains(path, "\\") {
		return path
	}
	var out strings.Builder
	for len(path) > 0 {
		i := strings.IndexByte(path, '\\')
		if i < 0 || i+1 == len(path) {
			out.WriteString(path)
			break
		}
		out.WriteString(path[:i])
		path = path[i+1:]
		if n := strings.IndexByte("abtnvfr", path[0]); n >= 0 {
			out.WriteByte("\a\b\t\n\v\f\r"[n])
		} else if len(path) >= 3 {
			if b, err := strconv.ParseUint(path[:3], 8, 9); err == nil {
				out.WriteByte(byte(b))
				path = path[3:]
				continue
			}
			out.WriteByte(path[0])
		} else {
			out.WriteByte(path[0])
		}
		path = path[1:]
	}
	return out.String()
}

func patchHeaderSides(header string) (string, string) {
	var a, b string
	if strings.HasPrefix(header, "\"") {
		for i := 1; i < len(header); i++ {
			if header[i] == '\\' {
				i++
				continue
			}
			if header[i] == '"' {
				if i+1 < len(header) && header[i+1] == ' ' {
					a, b = header[:i+1], header[i+2:]
				}
				break
			}
		}
	} else if strings.HasSuffix(header, "\"") {
		i := strings.IndexByte(header, '"')
		if i > 0 && header[i-1] == ' ' {
			a, b = header[:i-1], header[i:]
		}
	} else if strings.HasPrefix(header, "a/") {
		// Identical sides disambiguate unquoted names containing " b/".
		if i := len(header) / 2; i > 1 && i+3 <= len(header) && header[i:i+3] == " b/" && header[2:i] == header[i+3:] {
			return header[2:i], header[i+3:]
		}
		i := strings.Index(header, " b/")
		if i < 0 || strings.Contains(header[i+3:], " b/") {
			return "", ""
		}
		return header[2:i], header[i+3:]
	}
	a, b = unquotePatchPath(a), unquotePatchPath(b)
	old, _ := strings.CutPrefix(a, "a/")
	next, _ := strings.CutPrefix(b, "b/")
	if !strings.HasPrefix(a, "a/") {
		old = ""
	}
	if !strings.HasPrefix(b, "b/") {
		next = ""
	}
	return old, next
}

func patchFileSides(section string) (string, string) {
	header, rest, _ := strings.Cut(section, "\n")
	old, newPath := patchHeaderSides(strings.TrimPrefix(header, "diff --git "))
	for line := range strings.SplitSeq(rest, "\n") {
		switch {
		case strings.HasPrefix(line, "@@"):
			return old, newPath
		case strings.HasPrefix(line, "rename from "):
			old = unquotePatchPath(line[12:])
		case strings.HasPrefix(line, "rename to "):
			newPath = unquotePatchPath(line[10:])
		case strings.HasPrefix(line, "--- "), strings.HasPrefix(line, "+++ "):
			p, _, _ := strings.Cut(line[4:], "\t")
			p = unquotePatchPath(p)
			if p == "/dev/null" {
				p = ""
			}
			if line[0] == '-' {
				old = strings.TrimPrefix(p, "a/")
			} else {
				newPath = strings.TrimPrefix(p, "b/")
			}
		}
	}
	return old, newPath
}

// Go strings hold complete Unicode code points. At a UTF-16 truncation
// boundary the wire patch can also contain one escaped high surrogate.
type escapedDiffPatch struct {
	json.RawMessage
	units int
}

func clipDiffHunks(section string) any {
	var clipped, wire strings.Builder
	saved, offset, encoded := 0, 0, 0
	halves := 0
	inBody := false
	quoteSegment := func(s string) { q := jsJSON(s); wire.WriteString(q[1 : len(q)-1]) }
	for part := range strings.SplitAfterSeq(section, "\n") {
		line := strings.TrimSuffix(part, "\n")
		inBody = inBody || strings.HasPrefix(line, "@@")
		if inBody && len(line) > 1001 {
			if n := jsLength(line) - 1001; n > 0 {
				clipped.WriteString(section[saved:offset])
				prefix := utf16Prefix(line, 1001)
				clipped.WriteString(prefix)
				if jsLength(prefix) == 1000 {
					if halves == 0 {
						wire.WriteByte('"')
					}
					quoteSegment(clipped.String()[encoded:])
					next, _ := utf8.DecodeRuneInString(line[len(prefix):])
					high, _ := utf16.EncodeRune(next)
					fmt.Fprintf(&wire, `\u%04x`, high)
					halves++
					encoded = clipped.Len()
				}
				clipped.WriteString(message.NewPrinter(language.AmericanEnglish).Sprintf(" …[%d more characters]", n))
				saved = offset + len(line)
			}
		}
		offset += len(part)
	}
	if saved == 0 {
		return section
	}
	clipped.WriteString(section[saved:])
	if halves == 0 {
		return clipped.String()
	}
	quoteSegment(clipped.String()[encoded:])
	wire.WriteByte('"')
	return escapedDiffPatch{RawMessage: json.RawMessage(wire.String()), units: jsLength(clipped.String()) + halves}
}

func patchSections(patch string) iter.Seq[string] {
	return func(yield func(string) bool) {
		const start = "diff --git "
		for len(patch) > 0 {
			i := strings.Index(patch, "\n"+start)
			section := patch
			if i >= 0 {
				section, patch = patch[:i+1], patch[i+1:]
			} else {
				patch = ""
			}
			if !strings.HasPrefix(section, start) {
				continue
			}
			if !yield(section) {
				return
			}
		}
	}
}

func diffSection(patch, path string) (any, bool) {
	for section := range patchSections(patch) {
		old, next := patchFileSides(section)
		if next == "" {
			next = old
		}
		if next == path {
			return clipDiffHunks(section), true
		}
	}
	return nil, false
}

func validDiffRow(row object) bool {
	if _, ok := row["filename"].(string); !ok {
		return false
	}
	for _, k := range []string{"status", "previous_filename", "patch"} {
		if _, ok := row[k].(string); row[k] != nil && !ok {
			return false
		}
	}
	for _, k := range []string{"additions", "deletions"} {
		if v, ok := row[k].(float64); row[k] != nil && (!ok || !safeInteger(v)) {
			return false
		}
	}
	return true
}

func diffPagePatch(rows []any, page int) object {
	var patch strings.Builder
	var omitted []object
	for _, v := range rows {
		row := asObject(v)
		if !validDiffRow(row) {
			continue
		}
		path, hunks := rawString(row, "filename"), rawString(row, "patch")
		status := strings.ToLower(str(row, "status"))
		adds, _ := row["additions"].(float64)
		dels, _ := row["deletions"].(float64)
		if hunks == "" && (adds+dels > 0 || status == "modified") {
			omitted = append(omitted, object{"path": path, "additions": adds, "deletions": dels})
		}
		old := path
		if prev := rawString(row, "previous_filename"); status == "renamed" && prev != "" {
			old = prev
		}
		a, b := quotePatchPath("a/"+old), quotePatchPath("b/"+path)
		fmt.Fprintf(&patch, "diff --git %s %s\n", a, b)
		switch status {
		case "added":
			patch.WriteString("new file mode 100644\n")
			a = "/dev/null"
		case "removed":
			patch.WriteString("deleted file mode 100644\n")
			b = "/dev/null"
		case "renamed":
			sim := 100
			if hunks != "" || adds+dels > 0 {
				sim = 0
			}
			fmt.Fprintf(&patch, "similarity index %d%%\nrename from %s\nrename to %s\n", sim, quotePatchPath(old), quotePatchPath(path))
		}
		fmt.Fprintf(&patch, "--- %s\n+++ %s\n", a, b)
		patch.WriteString(hunks)
		if hunks != "" && !strings.HasSuffix(hunks, "\n") {
			patch.WriteByte('\n')
		}
	}
	v := object{"patch": patch.String(), "truncated": len(omitted) > 0, "nextCursor": nil}
	if len(rows) >= 30 {
		v["nextCursor"] = strconv.Itoa(page + 1)
	}
	if len(omitted) > 0 {
		v["omittedFileStats"] = omitted
	}
	return v
}
