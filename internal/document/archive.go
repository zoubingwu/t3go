package document

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/unicode"
)

const maxExpanded = 32 << 20

var drivePrefix = regexp.MustCompile(`^[a-zA-Z]:`)

func Supported(ext string) bool {
	switch ext {
	case ".docx", ".xlsx", ".pptx", ".odt", ".ods", ".odp", ".epub", ".ipynb", ".rtf":
		return true
	}
	return false
}

type documentArchive struct {
	files  map[string]string
	folded map[string]string
	ext    string
	notes  []string
}

func xmlEncoding(b []byte) string {
	encoding := unicode.UTF8
	switch {
	case bytes.HasPrefix(b, []byte{0xff, 0xfe}) || bytes.HasPrefix(b, []byte{'<', 0}):
		encoding = unicode.UTF16(unicode.LittleEndian, unicode.UseBOM)
	case bytes.HasPrefix(b, []byte{0xfe, 0xff}) || bytes.HasPrefix(b, []byte{0, '<'}):
		encoding = unicode.UTF16(unicode.BigEndian, unicode.UseBOM)
	default:
		b = bytes.TrimPrefix(b, []byte{0xef, 0xbb, 0xbf})
	}
	out, _ := encoding.NewDecoder().Bytes(b)
	return string(out)
}
func foldPart(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + 32
		}
		return r
	}, s)
}
func archiveName(f *zip.File) (string, error) {
	for extra := f.Extra; len(extra) >= 4; {
		field, n := binary.LittleEndian.Uint16(extra), int(binary.LittleEndian.Uint16(extra[2:]))
		extra = extra[4:]
		if n > len(extra) {
			return "", ErrRejected
		}
		v := extra[:n]
		extra = extra[n:]
		if field == 0x7075 && len(v) >= 6 && v[0] == 1 && binary.LittleEndian.Uint32(v[1:]) == crc32.ChecksumIEEE([]byte(f.Name)) {
			name, _ := unicode.UTF8.NewDecoder().Bytes(v[5:])
			return string(name), nil
		}
	}
	if f.Flags&0x800 == 0 {
		return charmap.CodePage437.NewDecoder().String(f.Name)
	}
	return unicode.UTF8.NewDecoder().String(f.Name)
}

func unpack(data []byte, ext string) (*documentArchive, error) {
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, ErrRejected
	}
	if len(z.File) > 2048 {
		panic(documentLimit{})
	}
	a := &documentArchive{files: map[string]string{}, folded: map[string]string{}, ext: ext}
	expanded := uint64(0)
	for _, f := range z.File {
		name, err := archiveName(f)
		if err != nil {
			return nil, err
		}
		if f.Flags&1 != 0 || strings.HasPrefix(name, "/") || strings.Contains(name, "\\") || drivePrefix.MatchString(name) || slices.Contains(strings.Split(name, "/"), "..") {
			return nil, ErrRejected
		}
		switch foldPart(path.Ext(name)) {
		case ".xml", ".rels", ".xhtml", ".html", ".htm", ".opf", ".svg":
		default:
			continue
		}
		size := f.UncompressedSize64
		if size > maxExpanded || size > max(1024, f.CompressedSize64*200) || expanded+size > maxExpanded {
			panic(documentLimit{})
		}
		expanded += size
		raw, err := f.OpenRaw()
		if err != nil {
			return nil, ErrRejected
		}
		var reader io.Reader = raw
		var zipped io.ReadCloser
		switch f.Method {
		case zip.Store:
			if f.CompressedSize64 != size {
				return nil, ErrRejected
			}
		case zip.Deflate:
			zipped = flate.NewReader(raw)
			reader = zipped
		default:
			return nil, ErrRejected
		}
		b, err := io.ReadAll(io.LimitReader(reader, int64(size)+1))
		if zipped != nil {
			zipped.Close()
		}
		if uint64(len(b)) > size {
			panic(documentLimit{})
		}
		if err != nil || uint64(len(b)) != size {
			return nil, ErrRejected
		}
		a.files[name] = xmlEncoding(b)
		key := foldPart(name)
		if _, ok := a.folded[key]; !ok {
			a.folded[key] = name
		}
	}
	return a, nil
}
func (a *documentArchive) part(name string) (string, bool) {
	if data, ok := a.files[name]; ok {
		return data, true
	}
	key, ok := a.folded[foldPart(name)]
	return a.files[key], ok
}
func (a *documentArchive) has(name string) bool { _, ok := a.part(name); return ok }
func (a *documentArchive) skip(name string) {
	a.notes = append(a.notes, "\n[Skipped document part: "+name+" (missing or invalid XML).]\n")
}
func (a *documentArchive) read(name string) *xmlNode {
	if data, ok := a.part(name); ok && data != "" {
		if n, err := parseXML(data, a.ext); err == nil {
			return n
		}
	}
	a.skip(name)
	return &xmlNode{name: "root"}
}
func partRels(name string) string { return path.Join(path.Dir(name), "_rels", path.Base(name)+".rels") }
func (a *documentArchive) mainPart(fallback string) string {
	if a.has("_rels/.rels") {
		for r := range a.read("_rels/.rels").all([]string{"Relationship"}, nil) {
			if r.attr("TargetMode") != "External" && strings.HasSuffix(r.attr("Type"), "/officeDocument") {
				target := strings.TrimPrefix(path.Clean(r.attr("Target")), "/")
				if r.attr("Target") != "" && a.has(target) {
					return target
				}
				break
			}
		}
	}
	return fallback
}
func (a *documentArchive) relations(name string) (map[string]*xmlNode, []string) {
	rels := map[string]*xmlNode{}
	var ids []string
	for r := range a.read(name).all([]string{"Relationship"}, nil) {
		if r.attr("TargetMode") == "External" {
			continue
		}
		id := r.attr("Id")
		if _, ok := rels[id]; !ok {
			ids = append(ids, id)
		}
		rels[id] = r
	}
	return rels, ids
}
func resolvePart(parent, target string) string {
	if strings.HasPrefix(target, "/") {
		return strings.TrimLeft(path.Clean(target), "/")
	}
	return strings.TrimLeft(path.Join("/", path.Dir(parent), target), "/")
}
func (e *extraction) archive(data []byte, ext string) (err error) {
	defer func() {
		switch v := recover(); v {
		case nil:
		case documentLimit{}:
			e.cut = true
		case ErrRejected:
			err = ErrRejected
		default:
			panic(v)
		}
	}()
	a, err := unpack(data, ext)
	if err != nil {
		return err
	}
	w := &documentWriter{extraction: e, epub: ext == ".epub"}
	switch ext {
	case ".docx":
		w.paragraphs(a.read(a.mainPart("word/document.xml")))
	case ".odt", ".ods", ".odp":
		a.openDocument(w)
	case ".epub":
		a.epub(w)
	case ".pptx":
		a.slides(w)
	case ".xlsx":
		a.workbook(w)
	default:
		return ErrRejected
	}
	for _, note := range a.notes {
		w.put(note)
	}
	return nil
}
func (a *documentArchive) openDocument(w *documentWriter) {
	content := a.read("content.xml")
	if a.ext == ".odt" {
		for c := range content.elements() {
			if b := c.child("body"); b != nil {
				content = b
			}
			break
		}
		w.paragraphs(content)
		return
	}
	name := "page"
	if a.ext == ".ods" {
		name = "table"
	}
	i := 0
	for part := range content.all([]string{name}, nil) {
		if name == "table" {
			w.put("\n\n## Sheet: " + part.attrOr("name", "Untitled") + "\n")
			w.table(part)
			continue
		}
		i++
		w.put(fmt.Sprintf("\n\n## Slide %d\n", i))
		notes := part.child("notes")
		if notes != nil {
			part.children = slices.DeleteFunc(part.children, func(c *xmlNode) bool { return c == notes })
		}
		w.paragraphs(part)
		if notes != nil && notes.cellText() {
			w.put("\nNotes:\n")
			w.paragraphs(notes)
		}
	}
}
func (a *documentArchive) epub(w *documentWriter) {
	root := a.read("META-INF/container.xml").first("rootfile").attr("full-path")
	if root == "" {
		if len(a.notes) == 0 {
			a.skip("EPUB package")
		}
		return
	}
	if decoded, err := url.PathUnescape(root); err == nil && utf8.ValidString(decoded) {
		if _, ok := a.files[decoded]; ok {
			root = decoded
		}
	}
	book := a.read(root)
	items := map[string]string{}
	for item := range book.all([]string{"item"}, nil) {
		items[item.attr("id")] = item.attr("href")
	}
	i := 0
	for ref := range book.all([]string{"itemref"}, nil) {
		i++
		w.put(fmt.Sprintf("\n\n## Chapter %d\n", i))
		href := items[ref.attr("idref")]
		if href == "" {
			a.skip(fmt.Sprintf("chapter %d", i))
			continue
		}
		if j := strings.IndexAny(href, "?#"); j >= 0 {
			href = href[:j]
		}
		decoded, err := url.PathUnescape(href)
		if err != nil || !utf8.ValidString(decoded) {
			a.skip(fmt.Sprintf("chapter %d", i))
			continue
		}
		w.paragraphs(a.read(path.Join(path.Dir(root), decoded)))
	}
}
func slideRelID(n, list, pres *xmlNode) string {
	for _, key := range n.attributeOrder {
		prefix, ok := strings.CutSuffix(key, ":id")
		if !ok {
			continue
		}
		ns := "xmlns:" + prefix
		binding := n.attrOr(ns, list.attrOr(ns, pres.attr(ns)))
		if binding == "http://schemas.openxmlformats.org/officeDocument/2006/relationships" || binding == "http://purl.oclc.org/ooxml/officeDocument/relationships" {
			return n.attr(key)
		}
	}
	return n.attrOr("r:id", n.attr("id"))
}
func stripPlaceholders(n *xmlNode) {
	n.children = slices.DeleteFunc(n.children, func(c *xmlNode) bool {
		return c.name == "sp" && slices.Contains([]string{"sldImg", "sldNum", "dt", "hdr", "ftr"}, c.first("ph").attr("type"))
	})
	for c := range n.elements() {
		stripPlaceholders(c)
	}
}
func (a *documentArchive) slides(w *documentWriter) {
	name := a.mainPart("ppt/presentation.xml")
	rels, _ := a.relations(partRels(name))
	var pres *xmlNode
	for c := range a.read(name).elements() {
		pres = c
		break
	}
	list := pres.child("sldIdLst")
	idx := 0
	for slide := range list.elements() {
		if slide.name != "sldId" {
			continue
		}
		idx++
		w.put(fmt.Sprintf("\n\n## Slide %d\n", idx))
		target := rels[slideRelID(slide, list, pres)].attr("Target")
		if target == "" {
			a.skip(fmt.Sprintf("slide relationship %d", idx))
			continue
		}
		slidePath := resolvePart(name, target)
		w.paragraphs(a.read(slidePath))
		relsPath := partRels(slidePath)
		if !a.has(relsPath) {
			continue
		}
		for r := range a.read(relsPath).all([]string{"Relationship"}, nil) {
			target := r.attr("Target")
			if target == "" || r.attr("TargetMode") == "External" || !strings.HasSuffix(r.attr("Type"), "/notesSlide") {
				continue
			}
			noteName := strings.TrimPrefix(target, "/")
			if !strings.HasPrefix(target, "/") {
				noteName = path.Join(path.Dir(slidePath), target)
			}
			notes := a.read(noteName)
			stripPlaceholders(notes)
			if notes.cellText() {
				w.put("Notes:\n")
				w.paragraphs(notes)
			}
		}
	}
}

var excelEscape = regexp.MustCompile(`_x005[Ff]_(x[0-9a-fA-F]{4}_)|_x([0-9a-fA-F]{4})_`)

// Decode each SpreadsheetML t/v independently, then combine adjacent UTF-16
// units. A rich-text style boundary can fall between the halves of one emoji.
func (w *documentWriter) xstring(root *xmlNode) {
	var units []uint16
	limit := w.remaining + 1
	appendText := func(s string) {
		for _, r := range s {
			if len(units) >= limit {
				return
			}
			units = utf16.AppendRune(units, r)
		}
	}
	var walk func(*xmlNode)
	walk = func(n *xmlNode) {
		if hiddenTags[n.name] || len(units) >= limit {
			return
		}
		if n.name != "t" && n.name != "v" {
			for c := range n.elements() {
				walk(c)
			}
			return
		}
		var text strings.Builder
		for _, c := range n.children {
			if c.name == "" {
				text.WriteString(c.data)
			}
		}
		s := text.String()
		for len(units) < limit {
			m := excelEscape.FindStringSubmatchIndex(s)
			if m == nil {
				appendText(s)
				break
			}
			appendText(s[:m[0]])
			if m[2] >= 0 {
				appendText("_" + s[m[2]:m[3]])
			} else {
				v, _ := strconv.ParseUint(s[m[4]:m[5]], 16, 16)
				units = append(units, uint16(v))
			}
			s = s[m[1]:]
		}
	}
	walk(root)
	w.put(string(utf16.Decode(units)))
}
func (n *xmlNode) firstText() string {
	if n != nil {
		for _, c := range n.children {
			if c.name == "" {
				return c.data
			}
		}
	}
	return ""
}
func arrayIndex(raw string) int {
	s := trimmed(raw)
	if s == "" {
		return 0
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		if n, err := strconv.ParseUint(s, 0, 32); err == nil {
			return int(n)
		}
		return -1
	}
	if v < 0 || v != math.Trunc(v) || v > math.MaxInt32 {
		return -1
	}
	return int(v)
}

type sheetStyles struct {
	formats    []*xmlNode
	custom     map[string]string
	dateSystem string
}

func (a *documentArchive) workbook(w *documentWriter) {
	name := a.mainPart("xl/workbook.xml")
	book := a.read(name)
	rels, order := a.relations(partRels(name))
	part := func(kind string) string {
		target := kind + ".xml"
		for _, id := range order {
			r := rels[id]
			if strings.HasSuffix(r.attr("Type"), "/"+kind) {
				if r.attr("Target") != "" {
					target = r.attr("Target")
				}
				break
			}
		}
		return resolvePart(name, target)
	}
	styles := sheetStyles{custom: map[string]string{}, dateSystem: "1900"}
	if slices.Contains([]string{"1", "true"}, book.first("workbookPr").attr("date1904")) {
		styles.dateSystem = "1904"
	}
	if p := part("styles"); a.has(p) {
		n := a.read(p)
		for f := range n.all([]string{"numFmt"}, nil) {
			styles.custom[f.attr("numFmtId")] = f.attr("formatCode")
		}
		styles.formats = slices.Collect(n.first("cellXfs").elements())
	}
	var shared []*xmlNode
	var populated []bool
	if p := part("sharedStrings"); a.has(p) {
		for n := range a.read(p).all([]string{"si"}, nil) {
			shared = append(shared, n)
			populated = append(populated, n.cellText())
		}
	}
	for sheet := range book.all([]string{"sheet"}, nil) {
		title := sheet.attrOr("name", "undefined")
		w.put("\n## Sheet: " + title + "\n")
		target := rels[sheet.attrOr("r:id", sheet.attr("id"))].attr("Target")
		if target == "" {
			a.skip("sheet relationship " + title)
			continue
		}
		rows := 0
		for row := range a.read(resolvePart(name, target)).all([]string{"row"}, nil) {
			var cells [512]*xmlNode
			next, last := 0, -1
			overflow := false
			for c := range row.elements() {
				if c.name != "c" {
					continue
				}
				col := 0
				for _, r := range c.attr("r") {
					if r < 'A' || r > 'Z' {
						break
					}
					col = min(514, col*26+int(r-'A'+1))
				}
				if col == 0 {
					col = next
				} else {
					col--
				}
				next = col + 1
				if !spreadsheetPopulated(c, populated) {
					continue
				}
				if col >= len(cells) {
					overflow = true
					continue
				}
				cells[col] = c
				last = max(last, col)
			}
			if last < 0 && !overflow {
				continue
			}
			rows++
			if rows > 10000 {
				panic(documentLimit{})
			}
			for i, c := range cells[:last+1] {
				if i > 0 {
					w.put("\t")
				}
				if c != nil {
					w.spreadsheetCell(c, shared, styles)
				}
			}
			w.put("\n")
			if overflow {
				panic(documentLimit{})
			}
		}
	}
}
func spreadsheetPopulated(c *xmlNode, shared []bool) bool {
	v := c.first("v")
	switch c.attr("t") {
	case "s":
		raw := trimmed(v.firstText())
		i := arrayIndex(raw)
		return raw != "" && i >= 0 && i < len(shared) && shared[i]
	case "inlineStr":
		return c.cellText()
	}
	if v != nil && v.cellText() {
		return true
	}
	for f := range c.all([]string{"f"}, nil) {
		if f.cellText() {
			return true
		}
	}
	return false
}
func (w *documentWriter) spreadsheetCell(c *xmlNode, shared []*xmlNode, styles sheetStyles) {
	v := c.first("v")
	raw := v.firstText()
	kind := c.attr("t")
	w.startCell()
	switch {
	case kind == "s":
		if i := arrayIndex(raw); i >= 0 && i < len(shared) {
			w.xstring(shared[i])
		}
	case kind == "inlineStr":
		w.xstring(c)
	case kind == "b" && (trimmed(raw) == "0" || trimmed(raw) == "1"):
		w.put(strconv.FormatBool(trimmed(raw) == "1"))
	case v != nil && v.cellText():
		w.xstring(v)
	default:
		for f := range c.all([]string{"f"}, nil) {
			w.inline(f)
		}
	}
	w.endCell()
	idx := arrayIndex(c.attr("s"))
	if (kind != "" && kind != "n") || trimmed(raw) == "" || idx < 0 || idx >= len(styles.formats) {
		return
	}
	id := styles.formats[idx].attr("numFmtId")
	if id == "" || id == "0" {
		return
	}
	format := ""
	if s := styles.custom[id]; s != "" {
		format = "; format=" + s
	}
	w.put(" [Excel numFmtId=" + id + format + "; date system " + styles.dateSystem + "]")
}
