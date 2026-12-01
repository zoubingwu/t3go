package document

import (
	"encoding/xml"
	"errors"
	"io"
	"iter"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/yuin/goldmark/util"
)

type xmlNode struct {
	name, data, image                                       string
	attrs                                                   map[string]string
	attributeOrder                                          []string
	children                                                []*xmlNode
	spaces                                                  int
	hasText, textChoice, compatibility, selected, epubTable bool
}

var hiddenTags = wordSet("head script style binary-data rPh delText moveFrom instrText delInstrText tracked-changes pPr positionH positionV sizeRelH sizeRelV fldData table-of-content-source illustration-index-source table-index-source object-index-source user-index-source alphabetical-index-source bibliography-source")
var hiddenImageStyle = regexp.MustCompile("(?i)(?:^|;)[" + whitespace + "]*(?:display[" + whitespace + "]*:[" + whitespace + "]*none|visibility[" + whitespace + "]*:[" + whitespace + "]*(?:hidden|collapse))[" + whitespace + "]*(?:!important[" + whitespace + "]*)?(?:;|$)")
var entityName = regexp.MustCompile(`^&([A-Za-z][A-Za-z0-9]{0,32});`)
var odfSpace = regexp.MustCompile("[ \t\r\n]+")
var errXML = errors.New("invalid document XML")

func wordSet(s string) map[string]bool {
	out := map[string]bool{}
	for k := range strings.FieldsSeq(s) {
		out[k] = true
	}
	return out
}
func trimmed(s string) string { return strings.Trim(s, whitespace) }
func isODF(ext string) bool   { return ext == ".odt" || ext == ".ods" || ext == ".odp" }
func qualified(n xml.Name) string {
	if n.Space == "" {
		return n.Local
	}
	return n.Space + ":" + n.Local
}
func literal(s string) *xmlNode { return &xmlNode{data: s, hasText: trimmed(s) != ""} }
func (n *xmlNode) elements() iter.Seq[*xmlNode] {
	return func(yield func(*xmlNode) bool) {
		if n != nil {
			for _, c := range n.children {
				if c.name != "" && !yield(c) {
					return
				}
			}
		}
	}
}
func (n *xmlNode) all(names, skip []string) iter.Seq[*xmlNode] {
	return func(yield func(*xmlNode) bool) {
		var walk func(*xmlNode) bool
		walk = func(n *xmlNode) bool {
			for c := range n.elements() {
				if slices.Contains(names, c.name) {
					if !yield(c) {
						return false
					}
				} else if !slices.Contains(skip, c.name) && !walk(c) {
					return false
				}
			}
			return true
		}
		walk(n)
	}
}
func (n *xmlNode) first(name string) *xmlNode {
	for c := range n.all([]string{name}, nil) {
		return c
	}
	return nil
}
func (n *xmlNode) child(name string) *xmlNode {
	for c := range n.elements() {
		if c.name == name {
			return c
		}
	}
	return nil
}
func (n *xmlNode) attr(name string) string {
	if n == nil {
		return ""
	}
	return n.attrs[name]
}
func (n *xmlNode) attrOr(name, other string) string {
	if n != nil {
		if v, ok := n.attrs[name]; ok {
			return v
		}
	}
	return other
}
func parseRepeat(s string) (int, bool) {
	if s == "" || strings.Trim(s, "0123456789") != "" {
		return 0, false
	}
	v, err := strconv.ParseUint(s, 10, 63)
	if err != nil || v > 1_000_001 {
		return 1_000_001, true
	}
	return int(v), v >= 1
}
func parseXML(source, ext string) (*xmlNode, error) {
	source = xmlInput(source)
	originalName := func(n xml.Name) string {
		key := qualified(n)
		if strings.Contains(key, "_t3") {
			key = decodeName.Replace(key)
		}
		return key
	}
	d := xml.NewDecoder(strings.NewReader(source))
	d.CharsetReader = func(_ string, r io.Reader) (io.Reader, error) { return r, nil }
	if ext == ".epub" {
		d.Entity = map[string]string{}
		for scan := source; len(scan) > 0; {
			i := strings.IndexByte(scan, '&')
			if i < 0 {
				break
			}
			ref := scan[i:]
			scan = ref[1:]
			match := entityName.FindStringSubmatchIndex(ref)
			if match == nil {
				continue
			}
			name := ref[match[2]:match[3]]
			if _, ok := d.Entity[name]; ok {
				continue
			}
			if entity, ok := util.LookUpHTML5EntityByName(name); ok {
				d.Entity[name] = string(entity.Characters)
			}
		}
	}
	root := &xmlNode{name: "root"}
	stack := []*xmlNode{root}
	names := []xml.Name{}
	nodes, roots := 0, 0
	for {
		offset := d.InputOffset()
		token, err := d.RawToken()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		parent := stack[len(stack)-1]
		switch t := token.(type) {
		case xml.StartElement:
			nodes++
			if nodes > 200000 || len(stack) > 128 {
				panic(documentLimit{})
			}
			if len(stack) == 1 {
				roots++
				if roots > 1 {
					return nil, errXML
				}
			}
			prefix, local := splitName(originalName(t.Name))
			n := &xmlNode{name: local, attrs: map[string]string{}}
			rawAttrs := map[string]string{}
			for _, a := range t.Attr {
				key := originalName(a.Name)
				_, name := splitName(key)
				if _, exists := rawAttrs[key]; exists {
					return nil, errXML
				}
				rawAttrs[key] = a.Value
				n.attrs[key] = a.Value
				n.attributeOrder = append(n.attributeOrder, key)
				if ext != ".epub" || (name != "colspan" && name != "rowspan") {
					n.attrs[name] = a.Value
				}
			}
			n.epubTable = ext == ".epub" && n.name == "table"
			if isODF(ext) && n.name == "s" {
				count, ok := parseRepeat(n.attrOr("c", "1"))
				if !ok {
					return nil, errXML
				}
				n.spaces = count
			}
			parent.children = append(parent.children, n)
			stack = append(stack, n)
			names = append(names, t.Name)
			if n.name == "AlternateContent" || n.name == "Choice" {
				key := "xmlns"
				if prefix != "" {
					key += ":" + prefix
				}
				for _, a := range slices.Backward(stack) {
					if v, ok := a.attrs[key]; ok {
						n.compatibility = v == "http://schemas.openxmlformats.org/markup-compatibility/2006"
						break
					}
				}
			}
			if ext == ".epub" && stack[1].name == "html" {
				if hidden, exists := rawAttrs["hidden"]; exists && !strings.EqualFold(hidden, "until-found") {
					n.name = ""
					n.data = ""
				}
				if n.name == "img" && trimmed(rawAttrs["alt"]) != "" && !hiddenImageStyle.MatchString(rawAttrs["style"]) {
					n.image = rawAttrs["alt"]
					n.hasText = true
				}
			}
		case xml.EndElement:
			if len(names) == 0 || names[len(names)-1] != t.Name {
				return nil, errXML
			}
			names = names[:len(names)-1]
			stack = stack[:len(stack)-1]
			finishNode(parent, stack, ext)
		case xml.ProcInst:
			if strings.EqualFold(t.Target, "xml") && (offset != 0 || t.Target != "xml") {
				return nil, errXML
			}
		case xml.CharData:
			value := string(t)
			if len(stack) == 1 && (strings.Trim(value, " \t\r\n") != "" || strings.HasPrefix(source[offset:], "<![CDATA[")) {
				return nil, errXML
			}
			parent.children = append(parent.children, literal(value))
			if trimmed(value) != "" {
				parent.hasText = true
			}
		}
	}
	if len(stack) != 1 || roots != 1 {
		return nil, errXML
	}
	return root, nil
}
func finishNode(n *xmlNode, ancestors []*xmlNode, ext string) {
	p := ancestors[len(ancestors)-1]
	choice := n.name == "Choice" && n.compatibility && p.name == "AlternateContent" && p.compatibility
	drop := n.name == "" || (ext == ".docx" && n.name == "del") || (isODF(ext) && n.name == "annotation" && p.name != "semantics") || choice && p.selected
	if ext == ".docx" && n.name == "r" {
		for c := range n.elements() {
			if c.name == "rPr" {
				for prop := range c.elements() {
					if prop.name == "vanish" && slices.Contains([]string{"true", "1", "on"}, prop.attrOr("val", "1")) {
						drop = true
					}
				}
			}
		}
	}
	if ext == ".pptx" && n.name == "timing" {
		drop = !slices.ContainsFunc(ancestors, func(a *xmlNode) bool {
			return !slices.Contains([]string{"root", "sld", "AlternateContent", "Choice", "Fallback"}, a.name)
		})
	}
	if ext == ".odp" && n.name == "page-thumbnail" {
		drop = slices.ContainsFunc(ancestors, func(a *xmlNode) bool { return a.name == "notes" })
	}
	if drop || n.name == "Fallback" && p.textChoice {
		p.children = p.children[:len(p.children)-1]
		return
	}
	if isODF(ext) && (n.name == "p" || n.name == "h") {
		collapseODF(n)
	}
	if ext == ".epub" && n.name == "ruby" && len(ancestors) > 1 && ancestors[1].name == "html" {
		separateRuby(n)
	}
	if n.name == "Fallback" && (n.hasText || hasInlineTab(n, true)) {
		p.children = slices.DeleteFunc(p.children, func(c *xmlNode) bool { return c.name == "Choice" && hasInlineTab(c, false) })
	}
	if hiddenTags[n.name] || (!n.hasText && n.name != "noBreakHyphen") {
		return
	}
	p.hasText = true
	if n.name == "Choice" {
		p.textChoice = true
	}
	if choice {
		p.selected = true
		p.children = slices.DeleteFunc(p.children, func(c *xmlNode) bool { return c != n && c.name == "Choice" && c.compatibility })
	}
}
func hasInlineTab(n *xmlNode, tab bool) bool {
	if hiddenTags[n.name] {
		return false
	}
	if n.name == "ptab" || tab && n.name == "tab" {
		return true
	}
	for c := range n.elements() {
		if hasInlineTab(c, tab) {
			return true
		}
	}
	return false
}
func collapseODF(n *xmlNode) {
	space := true
	var tail *xmlNode
	var visit func(*xmlNode)
	visit = func(n *xmlNode) {
		for _, c := range n.children {
			switch {
			case c.name == "":
				s := odfSpace.ReplaceAllString(c.data, " ")
				if space {
					s = strings.TrimPrefix(s, " ")
				}
				c.data = s
				if s != "" {
					space = strings.HasSuffix(s, " ")
					tail = c
				}
			case hiddenTags[c.name]:
			case c.spaces != 0 || slices.Contains([]string{"tab", "line-break", "p", "h"}, c.name):
				space = false
				tail = nil
			default:
				visit(c)
			}
		}
	}
	visit(n)
	if space && tail != nil {
		tail.data = strings.TrimSuffix(tail.data, " ")
	}
}
func separateRuby(n *xmlNode) {
	var parts []*xmlNode
	for _, c := range n.children {
		if c.name == "" && trimmed(c.data) == "" || hiddenTags[c.name] || c.name == "rp" && !c.hasText {
			continue
		}
		parts = append(parts, c)
	}
	for i, c := range parts {
		if c.name == "rt" && c.hasText && (i == 0 || parts[i-1].name != "rp") && (i+1 == len(parts) || parts[i+1].name != "rp") {
			c.children = append([]*xmlNode{literal("(")}, c.children...)
			c.children = append(c.children, literal(")"))
		}
	}
}
