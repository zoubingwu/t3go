package server

import (
	"bytes"
	"regexp"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/renderer"
	mdhtml "github.com/yuin/goldmark/renderer/html"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

type literalFindHTML struct{}

func (literalFindHTML) RegisterFuncs(r renderer.NodeRendererFuncRegisterer) {
	raw := func(w util.BufWriter, source []byte, n ast.Node, enter bool) (ast.WalkStatus, error) {
		if enter {
			var value []byte
			switch node := n.(type) {
			case *ast.HTMLBlock:
				value = node.Lines().Value(source)
				if node.HasClosure() {
					value = append(bytes.Clone(value), node.ClosureLine.Value(source)...)
				}
			case *ast.RawHTML:
				value = node.Segments.Value(source)
			}
			_, err := w.WriteString(html.EscapeString(string(value)))
			return ast.WalkSkipChildren, err
		}
		return ast.WalkContinue, nil
	}
	r.Register(ast.KindRawHTML, raw)
	r.Register(ast.KindHTMLBlock, raw)
}

var findMarkdown = goldmark.New(goldmark.WithExtensions(extension.GFM), goldmark.WithRendererOptions(mdhtml.WithUnsafe()))
var findBreaks = goldmark.New(goldmark.WithExtensions(extension.GFM), goldmark.WithRendererOptions(mdhtml.WithUnsafe(), mdhtml.WithHardWraps()))

type findSingleTilde struct{}

func (findSingleTilde) Trigger() []byte { return []byte{'~'} }
func (findSingleTilde) Parse(_ ast.Node, r text.Reader, _ parser.Context) ast.Node {
	line, seg := r.PeekLine()
	if len(line) > 1 && line[1] == '~' {
		return nil
	}
	r.Advance(1)
	return ast.NewTextSegment(seg.WithStop(seg.Start + 1))
}

var findUserMarkdown = goldmark.New(goldmark.WithExtensions(extension.GFM), goldmark.WithParserOptions(parser.WithInlineParsers(util.Prioritized(findSingleTilde{}, 100))), goldmark.WithRendererOptions(mdhtml.WithUnsafe(), mdhtml.WithHardWraps(), renderer.WithNodeRenderers(util.Prioritized(literalFindHTML{}, 100))))
var findBlocks = strings.Fields("address article aside blockquote br dd details div dl dt figcaption figure footer h1 h2 h3 h4 h5 h6 header hr li main nav ol p pre section summary table tbody td th thead tr ul")
var findHeading = regexp.MustCompile(`^ {0,3}#{1,6}([ \t].*)?$`)
var findHeadingEnd = regexp.MustCompile(`[ \t]+#+[ \t]*$`)
var findFence = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})(.*)$")

func findHeadingText(line string) (string, bool) {
	m := findHeading.FindStringSubmatch(line)
	if m == nil {
		return "", false
	}
	return strings.Trim(findHeadingEnd.ReplaceAllString(m[1], ""), jsWhitespace), true
}
func findPlan(s string) (title, body string) {
	lines := strings.Split(strings.ReplaceAll(strings.TrimPrefix(s, "\ufeff"), "\r\n", "\n"), "\n")
	title = "Proposed plan"
	fence := ""
	comment := false
	for _, l := range lines {
		m := findFence.FindStringSubmatch(l)
		if fence != "" {
			if m != nil && m[1][0] == fence[0] && len(m[1]) >= len(fence) && strings.TrimSpace(m[2]) == "" {
				fence = ""
			}
			continue
		}
		if comment || strings.HasPrefix(strings.TrimLeft(l, " "), "<!--") {
			comment = !strings.Contains(l, "-->")
			continue
		}
		if m != nil && (m[1][0] != '`' || !strings.Contains(m[2], "`")) {
			fence = m[1]
			continue
		}
		if t, ok := findHeadingText(l); ok && t != "" {
			title = t
			break
		}
	}
	i := 0
	for i < len(lines) {
		t, ok := findHeadingText(lines[i])
		if strings.TrimSpace(lines[i]) != "" && (!ok || t != "") {
			break
		}
		i++
	}
	if i < len(lines) {
		if _, ok := findHeadingText(lines[i]); ok {
			i++
		}
	}
	for i < len(lines) && strings.TrimSpace(lines[i]) == "" {
		i++
	}
	if i < len(lines) {
		if t, ok := findHeadingText(lines[i]); ok && strings.EqualFold(t, "Summary") {
			i++
		}
	}
	return title, strings.Trim(strings.Join(lines[i:], "\n"), "\r\n")
}

var findSkill = regexp.MustCompile(`\p{Sc}([a-zA-Z0-9][a-zA-Z0-9:_-]*)`)
var findCurrencyNumber = regexp.MustCompile(`^[0-9][0-9_]*(?:[kKmMbBtT]|[eE][0-9]+)?$`)
var findContext = regexp.MustCompile(`^t3-context://v1/[a-z][a-z0-9-]{0,39}/[a-zA-Z0-9_-]{1,128}$`)
var findLineBreak = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ")

func findSkillText(text string, skills map[string]string) string {
	if len(skills) == 0 {
		return text
	}
	var b strings.Builder
	last := 0
	for _, m := range findSkill.FindAllStringSubmatchIndex(text, -1) {
		name := text[m[2]:m[3]]
		label, ok := skills[name]
		if !ok || findCurrencyNumber.MatchString(name) || !strings.ContainsAny(name, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ") {
			continue
		}
		if m[0] > 0 && strings.TrimRight(text[:m[0]], jsWhitespace) == text[:m[0]] || m[1] < len(text) && strings.TrimLeft(text[m[1]:], jsWhitespace) == text[m[1]:] {
			continue
		}
		b.WriteString(text[last:m[0]])
		b.WriteString(label)
		last = m[1]
	}
	if last == 0 {
		return text
	}
	b.WriteString(text[last:])
	return b.String()
}

func findAttr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}
func findNodeText(n *html.Node) string {
	var b strings.Builder
	for x := range n.Descendants() {
		if x.Type == html.TextNode {
			b.WriteString(x.Data)
		}
	}
	return b.String()
}

type findTextRenderer struct {
	user       bool
	theme, cwd string
	skills     map[string]string
	labels     map[string]string
	text       strings.Builder
	segments   []string
}

func (r *findTextRenderer) flush() {
	if s := r.text.String(); strings.Trim(s, jsWhitespace) != "" {
		r.segments = append(r.segments, s)
	}
	r.text.Reset()
}
func (r *findTextRenderer) visit(n *html.Node, pre, skills bool) {
	if n.Type == html.TextNode {
		s := n.Data
		if skills {
			s = findSkillText(s, r.skills)
		}
		if !pre {
			s = findLineBreak.Replace(s)
		}
		r.proseText(n, s)
		return
	}
	if n.Type != html.ElementNode {
		return
	}
	href := findAttr(n, "href")
	if href == "" {
		href = findAttr(n, "src")
	}
	if r.user && findContext.MatchString(href) {
		r.flush()
		return
	}
	if n.Data == "a" && strings.HasPrefix(href, "t3-citation:") {
		if c := parseCitation(citationOpen + href + ")"); c != nil {
			r.flush()
			if c.Comment != nil {
				r.text.WriteString(findLineBreak.Replace(*c.Comment))
			}
			return
		}
	}
	if n.Data == "script" {
		return
	}
	if n.Data == "picture" {
		var src string
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			if child.Data == "source" && r.theme != "" && strings.Contains(findAttr(child, "media"), "prefers-color-scheme: "+r.theme) {
				src = findAttr(child, "srcset")
			}
			if child.Data == "img" {
				if src == "" {
					src = findAttr(child, "src")
				}
				r.fileText(src, "img", "")
				return
			}
		}
	}
	if n.Data == "a" || n.Data == "img" || n.Data == "code" && !pre {
		label := findNodeText(n)
		if n.Data == "code" {
			href = label
		}
		if r.fileText(href, n.Data, label) {
			return
		}
	}
	block := false
	for _, tag := range findBlocks {
		if n.Data == tag {
			block = true
			break
		}
	}
	if block {
		r.flush()
	}
	enabled := (skills || n.Data == "p" || n.Data == "li") && n.Data != "code" && n.Data != "a"
	for child := n.FirstChild; child != nil; child = child.NextSibling {
		r.visit(child, pre || n.Data == "pre", enabled)
	}
	if block {
		r.flush()
	}
}

const findPlaceholder = "[User attached one or more files without additional text. Respond using the conversation context and the attached files.]"

func renderFindItem(item object, cwd string, p object) ([]string, int) {
	s := rawString(item, "text")
	r := findTextRenderer{cwd: cwd, theme: rawString(p, "theme"), user: item["type"] == "user_message"}
	markdown := findMarkdown
	if item["type"] == "proposed_plan" {
		s = rawString(item, "markdown")
	}
	length := jsLength(s)
	if r.user {
		probe := s
		if len(probe) >= 11 && strings.EqualFold(probe[:11], "Ultrathink:") {
			probe = strings.TrimLeft(probe[11:], jsWhitespace)
		}
		if probe == findPlaceholder {
			return nil, length
		}
		markdown = findUserMarkdown
	} else if item["type"] == "proposed_plan" {
		title, body := findPlan(s)
		r.segments = append(r.segments, title)
		s = body
	} else if s == "" && item["streaming"] != true {
		s = "(empty response)"
	}
	var breaks bool
	s, breaks = findMarkedBlocks(s, item["type"] == "assistant_message")
	if breaks {
		markdown = findBreaks
	}
	if item["type"] != "proposed_plan" {
		r.skills = map[string]string{}
		for _, v := range arrayField(p, "skills") {
			skill := asObject(v)
			name := rawString(skill, "name")
			if _, ok := r.skills[name]; !ok {
				label := strings.Trim(rawString(skill, "displayName"), jsWhitespace)
				if label == "" {
					label = name
				}
				r.skills[name] = label
			}
		}
	}
	var b bytes.Buffer
	if err := markdown.Convert([]byte(s), &b); err != nil {
		return r.segments, length
	}
	root := &html.Node{Type: html.ElementNode, DataAtom: atom.Div, Data: "div"}
	nodes, err := html.ParseFragment(&b, root)
	if err != nil {
		return r.segments, length
	}
	for _, n := range nodes {
		root.AppendChild(n)
	}
	r.collectFileLabels(root)
	r.visit(root, false, false)
	r.flush()
	return r.segments, length
}
