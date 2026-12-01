package document

import (
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// Limits end extraction immediately while retaining text already rendered.
type documentLimit struct{}
type documentWriter struct {
	*extraction
	epub                                                    bool
	depth                                                   int
	started, space, midLine, breaking, endsWord, afterImage bool
	pending                                                 strings.Builder
}

func (w *documentWriter) thematic() {
	if w.midLine {
		w.breaking = true
	}
}
func (w *documentWriter) newLine() {
	if w.midLine {
		w.put("\n")
	}
}
func (w *documentWriter) startCell() {
	if w.depth == 0 {
		w.started = false
		w.space = false
	} else if w.started {
		w.space = true
	}
	w.depth++
}
func (w *documentWriter) endCell() {
	w.remaining -= w.pending.Len()
	w.breaking = false
	w.pending.Reset()
	w.depth--
	if w.depth > 0 && w.started {
		w.space = true
	}
}
func wordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsMark(r) || unicode.IsNumber(r) || r == '_'
}
func (w *documentWriter) put(s string) { w.emit(s, false) }
func (w *documentWriter) emit(raw string, image bool) {
	if w.breaking {
		hasContent := strings.Trim(raw, " \t") != ""
		if !hasContent && len(raw)+w.pending.Len() < w.remaining {
			w.pending.WriteString(raw)
			return
		}
		raw = w.pending.String() + raw
		if hasContent && !strings.HasPrefix(strings.TrimLeft(raw, " \t"), "\n") {
			raw = "\n" + raw
		}
		w.pending.Reset()
		w.breaking = false
	}
	if (image || w.afterImage) && w.endsWord && !(w.depth > 0 && w.started && w.space) {
		r, _ := utf8.DecodeRuneInString(strings.TrimLeft(raw, "\u00ad"))
		if wordRune(r) {
			raw = " " + raw
		}
	}
	for i, r := range raw {
		units := utf16.RuneLen(r)
		if w.remaining < units {
			w.remaining = 0
			raw = raw[:i]
			break
		}
		w.remaining -= units
	}
	value := strings.ReplaceAll(raw, "\x00", "")
	if w.depth > 0 {
		tail := strings.TrimRight(value, whitespace)
		trailingSpace := len(tail) != len(value)
		if content := strings.TrimLeft(tail, whitespace); content != "" {
			firstSpace := len(content) != len(tail)
			value = strings.Join(strings.FieldsFunc(content, func(r rune) bool { return strings.ContainsRune(whitespace, r) }), " ")
			if w.started && (w.space || firstSpace) {
				value = " " + value
			}
			w.started = true
			w.midLine = true
			w.space = trailingSpace
		} else {
			w.space = value != "" || w.space
			value = ""
		}
	} else if t := strings.TrimRight(value, " \t"); len(t) > 0 {
		w.midLine = t[len(t)-1] != '\n'
	}
	w.text.WriteString(value)
	if w.epub {
		if visible := strings.TrimRight(value, "\u00ad"); visible != "" {
			r, _ := utf8.DecodeLastRuneInString(visible)
			w.endsWord = wordRune(r)
			w.afterImage = image
		}
	}
	if w.remaining <= 0 {
		panic(documentLimit{})
	}
}

var headingStyle = regexp.MustCompile(`(?i)^Heading([1-6])$`)

func (w *documentWriter) inline(n *xmlNode) {
	switch {
	case hiddenTags[n.name]:
		return
	case n.image != "":
		w.emit(n.image, true)
	case n.name == "":
		w.put(n.data)
	case n.name == "txbxContent":
		w.paragraphs(n)
	case n.name == "tab" || n.name == "ptab" || n.name == "cell":
		w.put("\t")
	case n.name == "br" || n.name == "line-break" || n.name == "cr":
		w.put("\n")
	case n.name == "noBreakHyphen":
		w.put("\u2011")
	case n.spaces > 0:
		w.put(strings.Repeat(" ", min(1_000_000, n.spaces)))
	default:
		for _, c := range n.children {
			w.inline(c)
		}
	}
}
func (n *xmlNode) heading() int {
	if n.name == "h" {
		v, err := strconv.ParseFloat(n.attr("outline-level"), 64)
		if err != nil || math.IsNaN(v) || v == 0 {
			return 1
		}
		if v < 0 {
			panic(ErrRejected)
		}
		return int(min(v, 6))
	}
	if n.name != "p" {
		return int(n.name[1] - '0')
	}
	for prop := range n.all([]string{"pStyle"}, []string{"pPrChange", "txbxContent"}) {
		if m := headingStyle.FindStringSubmatch(prop.attr("val")); m != nil {
			return int(m[1][0] - '0')
		}
		break
	}
	return 0
}
func (w *documentWriter) paragraphs(n *xmlNode) {
	if hiddenTags[n.name] {
		return
	}
	if n.image != "" {
		w.emit(n.image, true)
		return
	}
	for _, c := range n.children {
		switch {
		case c.name == "":
			w.put(c.data)
		case c.name == "br" || c.name == "line-break" || c.name == "cr":
			w.put("\n")
		case c.name == "hr":
			w.thematic()
		case c.name == "tbl" || c.name == "table":
			w.table(c)
		case c.name == "pre" && c.hasText:
			w.newLine()
			w.inline(c)
			w.newLine()
		case c.name == "p" || c.name == "h" || len(c.name) == 2 && c.name[0] == 'h' && c.name[1] >= '1' && c.name[1] <= '6':
			w.thematic()
			if v := c.heading(); v > 0 {
				w.put(strings.Repeat("#", v) + " ")
			}
			w.inline(c)
			w.put("\n")
		case c.hasText && slices.Contains([]string{"blockquote", "figcaption", "aside", "address", "header", "footer"}, c.name):
			w.newLine()
			w.paragraphs(c)
			w.newLine()
		default:
			if c.name == "ol" || c.name == "ul" || c.name == "dl" {
				if !c.hasText {
					continue
				}
				w.newLine()
			}
			block := slices.Contains([]string{"li", "div", "section", "dt", "dd"}, c.name)
			if block {
				w.thematic()
			}
			w.paragraphs(c)
			if block {
				w.put("\n")
			}
		}
	}
}
func (n *xmlNode) odfValue() string {
	value := func(key string) string { return n.attrOr("office:"+key, n.attr(key)) }
	switch value("value-type") {
	case "void":
		return ""
	case "string":
		return value("string-value")
	case "boolean":
		return value("boolean-value")
	case "date":
		return value("date-value")
	case "time":
		return value("time-value")
	case "currency":
		if v := value("value"); trimmed(v) != "" {
			return trimmed(v + " " + value("currency"))
		}
		return ""
	case "percentage":
		if v := value("value"); trimmed(v) != "" {
			return v + " [ODF value-type=percentage]"
		}
		return ""
	default:
		return value("value")
	}
}
func (n *xmlNode) cellText() bool {
	if n.name == "covered-table-cell" {
		return false
	}
	if n.name == "" {
		return trimmed(n.data) != ""
	}
	if n.image != "" || trimmed(n.odfValue()) != "" || n.name == "noBreakHyphen" {
		return true
	}
	if hiddenTags[n.name] || n.spaces > 0 {
		return false
	}
	return slices.ContainsFunc(n.children, func(c *xmlNode) bool { return c.cellText() })
}
func (w *documentWriter) renderCell(n *xmlNode) {
	w.startCell()
	w.paragraphs(n)
	if !w.started {
		w.put(n.odfValue())
	}
	w.endCell()
}
func (n *xmlNode) repeat(key string) int {
	v, ok := parseRepeat(n.attrOr(key, "1"))
	if !ok {
		panic(ErrRejected)
	}
	return v
}

var leadingNumber = regexp.MustCompile(`^\+?([0-9]+)`)

func span(s string, defaultValue int) int {
	m := leadingNumber.FindStringSubmatch(strings.TrimLeft(s, " \t\r\n\f"))
	if m == nil {
		return defaultValue
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return 1_000_001
	}
	return min(n, 1_000_001)
}
func (w *documentWriter) table(n *xmlNode) {
	for c := range n.elements() {
		if c.name == "caption" {
			w.newLine()
			w.paragraphs(c)
			w.newLine()
		}
	}
	if n.epubTable {
		w.epubGrid(n)
		return
	}
	rows := 0
	for row := range n.all([]string{"tr", "table-row"}, []string{"caption"}) {
		cells := slices.Collect(row.all([]string{"tc", "table-cell", "covered-table-cell", "td", "th"}, nil))
		for len(cells) > 0 && !cells[len(cells)-1].cellText() {
			cells = cells[:len(cells)-1]
		}
		if len(cells) == 0 {
			continue
		}
		before := span(row.child("trPr").child("gridBefore").attr("val"), 0)
		for range row.repeat("number-rows-repeated") {
			rows++
			if rows > 10000 {
				panic(documentLimit{})
			}
			column, gap := before, before
			for _, cell := range cells {
				width := max(1, span(cell.child("tcPr").child("gridSpan").attr("val"), 1))
				for range cell.repeat("number-columns-repeated") {
					column += width
					if column > 512 {
						panic(documentLimit{})
					}
					if gap > 0 {
						w.put(strings.Repeat("\t", gap))
					}
					gap = width
					if cell.name != "covered-table-cell" {
						w.renderCell(cell)
					}
				}
			}
			w.put("\n")
		}
	}
}
func (w *documentWriter) epubGrid(n *xmlNode) {
	var occupied [512]int
	rowIndex, count := 0, 0
	for part := range n.elements() {
		group := part.name == "thead" || part.name == "tbody" || part.name == "tfoot"
		if !group && part.name != "tr" {
			continue
		}
		rows := []*xmlNode{part}
		if group {
			clear(occupied[:])
			rows = part.children
		}
		for _, row := range rows {
			if row.name != "tr" {
				continue
			}
			rowIndex++
			var cells []*xmlNode
			lastText, lastCell := -1, -1
			for c := range row.elements() {
				if c.name == "td" || c.name == "th" {
					if c.cellText() {
						lastText = len(cells)
					}
					if span(c.attr("rowspan"), 1) != 1 {
						lastCell = len(cells)
					}
					cells = append(cells, c)
				}
			}
			if lastText >= 0 {
				count++
				if count > 10000 {
					panic(documentLimit{})
				}
				if count == 1 {
					w.newLine()
				}
			}
			col, last := 0, 0
			for i, c := range cells[:max(lastCell, lastText)+1] {
				for col < len(occupied) && occupied[col] > rowIndex {
					col++
				}
				end := col + max(1, min(1000, span(c.attr("colspan"), 1)))
				if col >= len(occupied) && c.cellText() {
					panic(documentLimit{})
				}
				if height := span(c.attr("rowspan"), 1); height != 1 {
					endRow := rowIndex + min(65534, height)
					if height == 0 {
						endRow = math.MaxInt
					}
					for k := col; k < min(end, len(occupied)); k++ {
						occupied[k] = max(occupied[k], endRow)
					}
				}
				if col < len(occupied) && i <= lastText {
					if col > last {
						w.put(strings.Repeat("\t", col-last))
					}
					w.renderCell(c)
					last = col
				}
				col = end
			}
			if lastText >= 0 {
				w.put("\n")
			}
		}
		if group {
			clear(occupied[:])
		}
	}
}
