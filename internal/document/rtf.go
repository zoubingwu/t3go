package document

import (
	"bytes"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf16"

	"golang.org/x/text/encoding/htmlindex"
)

var fontCharset = map[int]string{0: "windows-1252", 77: "macintosh", 128: "shift_jis", 129: "euc-kr", 134: "gbk", 136: "big5", 161: "windows-1253", 162: "windows-1254", 163: "windows-1258", 177: "windows-1255", 178: "windows-1256", 186: "windows-1257", 204: "windows-1251", 222: "windows-874", 238: "windows-1250", 255: "ibm866"}
var rtfPages = map[int]string{0: "windows-1252", 866: "ibm866", 874: "windows-874", 932: "shift_jis", 936: "gbk", 949: "euc-kr", 950: "big5", 10000: "macintosh", 54936: "gb18030", 65001: "utf-8"}
var rtfSymbols = map[string]string{"endash": "–", "emdash": "—", "enspace": "\u2002", "emspace": "\u2003", "qmspace": "\u2005", "lquote": "‘", "rquote": "’", "ldblquote": "“", "rdblquote": "”", "bullet": "•", "zwj": "\u200d", "zwnj": "\u200c", "ltrmark": "\u200e", "rtlmark": "\u200f", "~": "\u00a0", "_": "\u2011", "-": ""}
var rtfWord = regexp.MustCompile(`^([a-zA-Z]+)(-?[0-9]+)? ?`)

func rtfPage(n int) string {
	if n >= 1250 && n <= 1258 {
		return "windows-" + strconv.Itoa(n)
	}
	return rtfPages[n]
}

type rtfStyle struct {
	skip, deleted, hidden, fontTable, fontFile bool
	uc, font                                   int
	page                                       string
}
type rtfReader struct {
	out                   *extraction
	state                 rtfStyle
	stack                 []rtfStyle
	fonts                 map[int]string
	defaultFont, fallback int
	pending               uint16
	encoded               []byte
}

func (r *rtfReader) visible() bool { return !r.state.skip && !r.state.deleted && !r.state.hidden }
func (r *rtfReader) emit(text string) {
	if text == "" {
		return
	}
	if r.pending != 0 {
		r.out.add("�")
		r.pending = 0
	}
	r.out.add(text)
}
func (r *rtfReader) unicode(n uint16) {
	if r.pending != 0 && n >= 0xdc00 && n <= 0xdfff {
		r.out.add(string(utf16.DecodeRune(rune(r.pending), rune(n))))
		r.pending = 0
		return
	}
	if n >= 0xd800 && n <= 0xdbff {
		if r.pending != 0 {
			r.out.add("�")
		}
		r.pending = n
		return
	}
	r.emit(string(rune(n)))
}
func (r *rtfReader) flush() {
	if len(r.encoded) == 0 {
		return
	}
	page := r.fonts[r.state.font]
	if page == "" {
		page = r.state.page
	}
	enc, err := htmlindex.Get(page)
	if err == nil {
		b, _ := enc.NewDecoder().Bytes(r.encoded)
		r.emit(strings.TrimPrefix(string(b), "\ufeff"))
	}
	r.encoded = r.encoded[:0]
}
func (r *rtfReader) addByte(b byte) {
	if len(r.encoded) == 0 && b < 128 || b < 0x30 {
		r.flush()
		r.emit(string(rune(b)))
		return
	}
	if len(r.encoded) >= 4_000_004 {
		r.flush()
	}
	r.encoded = append(r.encoded, b)
}
func (r *rtfReader) control(word string, n int) error {
	st := &r.state
	switch word {
	case "fonttbl":
		st.fontTable = true
		st.skip = true
	case "fontfile":
		st.fontFile = true
	case "colortbl", "stylesheet", "info", "pict", "object", "fldinst", "header", "headerf", "headerl", "headerr", "footer", "footerf", "footerl", "footerr":
		st.skip = true
	case "deff":
		r.defaultFont = n
		st.font = n
	case "f":
		st.font = n
		if st.fontTable {
			delete(r.fonts, n)
		}
	case "fcharset":
		if st.fontTable {
			if n == 1 {
				delete(r.fonts, st.font)
			} else if label := fontCharset[n]; label != "" {
				r.fonts[st.font] = label
			}
		}
	case "cpg":
		if page := rtfPage(n); st.fontTable && !st.fontFile && page != "" {
			r.fonts[st.font] = page
		}
	case "deleted":
		st.deleted = n != 0
	case "v":
		st.hidden = n != 0
	case "plain":
		st.deleted = false
		st.hidden = false
		st.font = r.defaultFont
	case "mac":
		st.page = "macintosh"
	case "ansicpg":
		st.page = rtfPage(n)
		if st.page == "" {
			return ErrRejected
		}
	case "uc":
		if n < 0 || int64(n) > 1<<53-1 {
			return ErrRejected
		}
		st.uc = n
	case "u":
		if r.visible() {
			r.unicode(uint16(n))
		}
		r.fallback = st.uc
	case "par", "line", "sect", "page", "column":
		if r.visible() {
			r.emit("\n")
		}
	case "tab":
		if r.visible() {
			r.emit("\t")
		}
	case "row":
		if !st.skip {
			r.emit("\n")
		}
	case "cell":
		if !st.skip {
			r.emit("\t")
		}
	default:
		if r.visible() {
			r.emit(rtfSymbols[word])
		}
	}
	return nil
}

func (r *rtfReader) escape(src []byte) (int, error) {
	if len(src) == 0 {
		return 0, nil
	}
	if len(src) >= 3 && src[0] == '\'' {
		if b, e := strconv.ParseUint(string(src[1:3]), 16, 8); e == nil {
			if r.fallback > 0 {
				r.fallback--
			} else if r.visible() {
				r.addByte(byte(b))
			}
			return 3, nil
		}
	}
	if loc := rtfWord.FindSubmatchIndex(src[:min(79, len(src))]); loc != nil {
		count := loc[1]
		word := string(src[loc[2]:loc[3]])
		n := math.MinInt
		if loc[4] >= 0 {
			n, _ = strconv.Atoi(string(src[loc[4]:loc[5]]))
		}
		if word == "bin" {
			if n < 0 || int64(n) > 1<<53-1 {
				return 0, ErrRejected
			}
			count += min(n, len(src)-count)
		}
		if r.fallback > 0 {
			r.fallback--
			return count, nil
		}
		r.flush()
		return count, r.control(word, n)
	}
	b := src[0]
	if r.fallback > 0 {
		r.fallback--
	} else if r.visible() && (b == '\\' || b == '{' || b == '}') {
		r.addByte(b)
	} else {
		r.flush()
		if b == '*' {
			r.state.skip = true
		} else if r.visible() {
			if b == '\r' || b == '\n' {
				r.emit("\n")
			} else {
				r.emit(rtfSymbols[string(b)])
			}
		}
	}
	return 1, nil
}

func (e *extraction) rtf(src []byte) error {
	if !bytes.HasPrefix(src, []byte(`{\rtf`)) {
		return ErrRejected
	}
	r := rtfReader{out: e, state: rtfStyle{page: "windows-1252", uc: 1}, fonts: make(map[int]string)}
	for i := 0; i < len(src) && !e.cut; i++ {
		switch b := src[i]; b {
		case '{', '}':
			r.flush()
			r.fallback = 0
			if b == '{' {
				r.stack = append(r.stack, r.state)
				if len(r.stack) > 128 {
					e.cut = true
					return nil
				}
			} else if n := len(r.stack); n > 0 {
				r.state = r.stack[n-1]
				r.stack = r.stack[:n-1]
			}
		case '\\':
			n, err := r.escape(src[i+1:])
			if err != nil {
				return err
			}
			i += n
		case '\r', '\n':
		default:
			if r.fallback > 0 {
				r.fallback--
			} else if r.visible() {
				r.addByte(b)
			}
		}
	}
	r.flush()
	if r.pending != 0 {
		e.add("�")
	}
	return nil
}
