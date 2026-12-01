package server

import (
	"math"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"
	"golang.org/x/text/unicode/norm"
)

func paletteSpace(r rune) bool { return strings.ContainsRune(jsWhitespace, r) }
func paletteCJK(r rune) bool {
	return r >= 0x3040 && r <= 0x30ff || r >= 0x3400 && r <= 0x4dbf || r >= 0x4e00 && r <= 0x9fff || r >= 0xf900 && r <= 0xfaff
}

type paletteQuery struct {
	words, long, short []string
	exact              bool
}

var straightApostrophe = strings.NewReplacer("’", "'", "‘", "'")

func tokenizePaletteQuery(input string) paletteQuery {
	raw := []rune(strings.Trim(input, jsWhitespace))
	q := paletteQuery{exact: len(raw) > 2 && strings.ContainsRune("\"“”", raw[0]) && strings.ContainsRune("\"“”", raw[len(raw)-1])}
	clean := strings.Trim(input, jsWhitespace+"\"'`“”‘’")
	q.words = strings.FieldsFunc(cases.Lower(language.Und).String(norm.NFC.String(straightApostrophe.Replace(clean))), paletteSpace)
	for _, token := range q.words {
		n := utf8.RuneCountInString(token)
		if n >= 3 || n == 2 && strings.ContainsFunc(token, func(r rune) bool { return paletteCJK(r) || r >= 0xac00 && r <= 0xd7af }) {
			q.long = append(q.long, token)
		} else {
			q.short = append(q.short, token)
		}
	}
	return q
}

type paletteUnits []uint16

func unitsOf(s string) paletteUnits { return utf16.Encode([]rune(s)) }
func (u paletteUnits) at(i int) rune {
	if i < 0 || i >= len(u) {
		return 0
	}
	return rune(u[i])
}
func paletteAlnum(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }
func paletteWordStart(before, prev, c, next rune) bool {
	if (prev == '\'' || prev == '’') && paletteAlnum(before) {
		return false
	}
	return (paletteAlnum(c) || unicode.Is(unicode.So, c)) && (!paletteAlnum(prev) || unicode.IsLower(prev) && unicode.IsUpper(c) || unicode.IsUpper(prev) && unicode.IsUpper(c) && unicode.IsLower(next) || unicode.IsNumber(prev) != unicode.IsNumber(c) || paletteCJK(c))
}
func (u paletteUnits) starts(i int) bool {
	c := u.at(i)
	return !paletteAlnum(c) && !unicode.Is(unicode.So, c) || paletteWordStart(u.at(i-2), u.at(i-1), c, u.at(i+1))
}
func (u paletteUnits) ends(i int) bool { return !paletteAlnum(u.at(i)) || u.starts(i) }

func (u paletteUnits) find(word paletteUnits, from int) int {
	if len(word) == 0 {
		return -1
	}
	for from+len(word) <= len(u) {
		i := slices.Index(u[from:len(u)-len(word)+1], word[0])
		if i < 0 {
			break
		}
		from += i
		if slices.Equal(u[from:from+len(word)], word) {
			return from
		}
		from++
	}
	return -1
}

type tokenHits struct {
	positions []int
	quality   float64
}

func isHexRef(units paletteUnits) bool {
	if len(units) < 7 {
		return false
	}
	digit := false
	for _, c := range units {
		switch {
		case c >= '0' && c <= '9':
			digit = true
		case c >= 'a' && c <= 'f', c >= 'A' && c <= 'F':
		default:
			return false
		}
	}
	return digit
}

func messageTokenHits(source, text, token paletteUnits, firstOnly bool) tokenHits {
	var hits tokenHits
	start, end, hex := 0, -1, false
	for i := text.find(token, 0); i >= 0; i = text.find(token, i+1) {
		last := i + len(token)
		if last > end {
			start, end = i, last
			for start > 0 && paletteAlnum(source.at(start-1)) {
				start--
			}
			for end < len(source) && paletteAlnum(source.at(end)) {
				end++
			}
			hex = isHexRef(source[start:end])
		}
		if hex && i > start {
			continue
		}
		score := 0.3
		if source.starts(i) {
			score = 0.8
			if source.ends(last) {
				score = 1
			}
		}
		if score > hits.quality {
			hits = tokenHits{[]int{i}, score}
			if firstOnly && score == 1 {
				break
			}
		} else if !firstOnly && score == hits.quality {
			hits.positions = append(hits.positions, i)
		}
	}
	return hits
}

type messageToken struct {
	text, folded            paletteUnits
	nonASCII, short, grades bool
}

type messageMatcher struct {
	tokens               []messageToken
	q                    paletteQuery
	phrase, foldedPhrase *regexp.Regexp
}

func withoutMarks(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsMark(r) {
			return -1
		}
		return r
	}, s)
}
func hasNonASCII(s string) bool { return strings.ContainsFunc(s, func(r rune) bool { return r > 127 }) }

func newMessageMatcher(q paletteQuery) messageMatcher {
	m := messageMatcher{q: q}
	var words, folded []string
	for _, w := range q.words {
		f := withoutMarks(foldPaletteText(w))
		m.tokens = append(m.tokens, messageToken{unitsOf(w), unitsOf(f), hasNonASCII(w), utf8.RuneCountInString(w) < 4, slices.Contains(q.long, w)})
		words = append(words, regexp.QuoteMeta(w))
		folded = append(folded, regexp.QuoteMeta(f))
	}
	if len(words) > 1 {
		gap := "[" + jsWhitespace + "]+"
		if q.exact {
			gap = "[" + jsWhitespace + "]{1,16}"
		}
		m.phrase = regexp.MustCompile("(?i)" + strings.Join(words, gap))
		m.foldedPhrase = regexp.MustCompile("(?i)" + strings.Join(folded, gap))
	}
	return m
}
func phraseOffset(re *regexp.Regexp, source paletteUnits, text string, exact bool) int {
	if re == nil {
		return -1
	}
	text = straightApostrophe.Replace(text)
	base, offset := 0, 0
	for base < len(text) {
		p := re.FindStringIndex(text[base:])
		if p == nil {
			break
		}
		start := offset + jsLength(text[base:base+p[0]])
		end := start + jsLength(text[base+p[0]:base+p[1]])
		if exact && source.starts(start) && source.ends(end) || !exact && !paletteAlnum(source.at(start-1)) && !paletteAlnum(source.at(end)) {
			return start
		}
		r, n := utf8.DecodeRuneInString(text[base+p[0]:])
		base += p[0] + n
		offset = start + utf16.RuneLen(r)
	}
	return -1
}

type tokenPosition struct{ at, word int }

func (m messageMatcher) match(text string) (float64, int) {
	src := unitsOf(text)
	plain := cases.Lower(language.Und).String(text)
	if jsLength(plain) != len(src) {
		plain = foldPaletteText(text)
	}
	lower := unitsOf(plain)
	nonASCII := hasNonASCII(text)
	var folded string
	var fold paletteUnits
	quality := 1.0
	var positions []tokenPosition
	for i, t := range m.tokens {
		h := messageTokenHits(src, lower, t.text, len(m.tokens) == 1)
		if h.quality != 1 && len(t.folded) > 0 && (nonASCII || t.nonASCII) {
			if fold == nil {
				folded = foldPaletteText(text)
				fold = unitsOf(folded)
			}
			h = messageTokenHits(src, fold, t.folded, len(m.tokens) == 1)
		}
		if h.quality == 0 || h.quality == 0.3 && t.short {
			return 0, 0
		}
		if t.grades {
			quality = min(quality, h.quality)
		}
		for _, p := range h.positions {
			positions = append(positions, tokenPosition{p, i})
		}
	}
	if len(positions) == 0 {
		return 0, 0
	}
	if at := phraseOffset(m.phrase, src, plain, m.q.exact); at >= 0 {
		return quality + 0.25, at
	}
	if m.foldedPhrase != nil && (nonASCII || hasNonASCII(strings.Join(m.q.words, ""))) {
		if fold == nil {
			folded = foldPaletteText(text)
		}
		if at := phraseOffset(m.foldedPhrase, src, folded, m.q.exact); at >= 0 {
			return quality + 0.25, at
		}
	}
	if m.q.exact && (len(m.q.words) > 1 || quality < 1) {
		return 0, 0
	}
	if len(m.tokens) == 1 {
		return quality, positions[0].at
	}
	sort.SliceStable(positions, func(i, j int) bool { return positions[i].at < positions[j].at })
	counts := make([]int, len(m.tokens))
	at, span, left, covered := positions[0].at, math.MaxInt, 0, 0
	for _, p := range positions {
		counts[p.word]++
		if counts[p.word] == 1 {
			covered++
		}
		for covered == len(counts) {
			first := positions[left]
			if gap := p.at - first.at; gap < span {
				at, span = first.at, gap
			}
			counts[first.word]--
			if counts[first.word] == 0 {
				covered--
			}
			left++
		}
	}
	if len(m.q.long) > 1 && span <= 60 {
		quality += 0.1
	}
	return quality, at
}

var snippetMarks = regexp.MustCompile("\\*\\*|`+")
var tokenInHook = regexp.MustCompile(`(/(?:v1/hooks/[0-9a-f]{16}|api/hooks)/[^/` + jsWhitespace + `"'\\]+/)[A-Za-z0-9_-]+`)

func messageSnippet(text string, offset int) string {
	u := unitsOf(text)
	start := max(0, offset-24)
	if start > 0 {
		for i := start; i < offset; i++ {
			if paletteSpace(u.at(i)) {
				start = i + 1
				break
			}
		}
		if c := u.at(start); c >= 0xdc00 && c <= 0xdfff {
			start++
		}
	}
	end := min(len(u), start+480)
	if c := u.at(end); c >= 0xdc00 && c <= 0xdfff {
		end++
	}
	shown := strings.Join(strings.FieldsFunc(snippetMarks.ReplaceAllString(string(utf16.Decode(u[start:end])), ""), paletteSpace), " ")
	s := utf16Prefix(shown, 238)
	if s != shown || end < len(u) {
		s += "…"
	}
	if start > 0 {
		s = "…" + s
	}
	return s
}
