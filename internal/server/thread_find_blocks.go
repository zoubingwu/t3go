package server

import (
	"regexp"
	"strings"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
)

var findInsightOpen = regexp.MustCompile("^( {0,3})(`?)★ Insight[ \t]+─{3,}(`?)[ \t]*$")
var findInsightClose = regexp.MustCompile("^( {0,3})(`?)─{3,}(`?)[ \t]*$")
var findPreserveBreaks = regexp.MustCompile("(?m)^★ Insight(?:[" + jsWhitespace + "]|─)|^`★ Insight[ \t]+─{3,}`[ \t]*$")
var findAlertMarker = regexp.MustCompile(`(?i)^( *>[ \t]?)[[]!(?:NOTE|TIP|IMPORTANT|WARNING|CAUTION)\][ \t]*$`)

// Identify code and HTML before rewriting marker lines. Markers inside examples
// stay searchable verbatim. A quoted or listed opener cannot start an insight.
func findMarkedBlocks(s string, assistant bool) (string, bool) {
	hasInsight := assistant && strings.Contains(s, "★ Insight")
	if !hasInsight && !strings.Contains(s, "[!") {
		return s, false
	}
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
	breaks := hasInsight && findPreserveBreaks.MatchString(s)
	src := []byte(s)
	root := findMarkdown.Parser().Parse(text.NewReader(src))
	lines := strings.Split(s, "\n")
	protected := make(map[int]bool)
	_ = ast.Walk(root, func(n ast.Node, enter bool) (ast.WalkStatus, error) {
		if !enter {
			return ast.WalkContinue, nil
		}
		switch n.Kind() {
		case ast.KindCodeBlock, ast.KindFencedCodeBlock, ast.KindHTMLBlock:
			segs := n.Lines()
			for i := 0; i < segs.Len(); i++ {
				line := segs.At(i)
				start := strings.LastIndexByte(s[:line.Start], '\n') + 1
				protected[start] = true
			}
			return ast.WalkSkipChildren, nil
		}
		return ast.WalkContinue, nil
	})
	in := false
	indent := ""
	offset := 0
	for i, line := range lines {
		pos := offset
		offset += len(line) + 1
		if protected[pos] {
			if in {
				lines[i] = "> " + line
			}
			continue
		}
		if hasInsight && !in {
			if m := findInsightOpen.FindStringSubmatch(line); m != nil && m[2] == m[3] {
				in = true
				indent = m[1]
				lines[i] = ">"
				continue
			}
		}
		if in {
			if m := findInsightClose.FindStringSubmatch(line); m != nil && m[2] == m[3] && m[1] == indent {
				in = false
				lines[i] = ""
				continue
			}
			lines[i] = "> " + line
			continue
		}
		if m := findAlertMarker.FindStringSubmatch(line); m != nil {
			lines[i] = m[1]
		}
	}
	return strings.Join(lines, "\n"), breaks
}
