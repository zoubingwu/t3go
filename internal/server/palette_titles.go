package server

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

type paletteField struct {
	value   string
	units   paletteUnits
	starts  []bool
	weight  float64
	context bool
}

func newPaletteField(value string, weight float64, context bool) paletteField {
	text := foldPaletteText(value)
	u := unitsOf(text)
	f := paletteField{text, u, make([]bool, len(u)+1), weight, context}
	r := []rune(value)
	before, prev := rune(0), rune(0)
	at := 0
	for i, c := range r {
		var next rune
		if i+1 < len(r) {
			next = r[i+1]
		}
		f.starts[at] = paletteWordStart(before, prev, c, next)
		at += utf16.RuneLen(c)
		before, prev = prev, c
	}
	return f
}
func (f paletteField) wordEnd(i int) int {
	end := i + 1
	for end < len(f.units) && !f.starts[end] && paletteAlnum(f.units.at(end)) {
		end++
	}
	return end
}

func oneSearchEdit(a, b paletteUnits, swapsOnly bool) bool {
	if len(a) > len(b)+1 || len(b) > len(a)+1 || swapsOnly && len(a) != len(b) {
		return false
	}
	for len(a) > 0 && len(b) > 0 && a[0] == b[0] {
		a, b = a[1:], b[1:]
	}
	swap := len(a) > 1 && len(b) > 1 && a[0] == b[1] && a[1] == b[0] && slices.Equal(a[2:], b[2:])
	if swapsOnly || swap {
		return swap
	}
	return len(a) == 0 && len(b) <= 1 || len(b) == 0 && len(a) <= 1 || len(a) > 0 && len(b) > 0 && (slices.Equal(a[1:], b[1:]) || slices.Equal(a[1:], b) || slices.Equal(a, b[1:]))
}

func (f paletteField) joined(token paletteUnits) bool {
	first := slices.Index(f.starts, true)
	for start := f.units.find(token[:1], 0); start >= 0; start = f.units.find(token[:1], start+1) {
		if !f.starts[start] {
			continue
		}
		at, remain := start, token
		pieces := 0
		longWords := true
		for len(remain) > 0 && at < len(f.units) {
			end := f.wordEnd(at)
			word := f.units[at:end]
			if len(remain) <= len(word) && slices.Equal(word[:len(remain)], remain) {
				if pieces > 0 && (len(remain) == len(word) || len(remain) >= 3 || start == first || longWords) {
					return true
				}
				break
			}
			if len(remain) < len(word) || !slices.Equal(remain[:len(word)], word) {
				break
			}
			longWords = longWords && len(word) >= 3
			remain = remain[len(word):]
			pieces++
			at = end
			for at < len(f.units) && !f.starts[at] {
				at++
			}
		}
	}
	return false
}

func (f paletteField) tokenScore(token paletteUnits, primary, midword, typos bool) float64 {
	if len(token) == 0 || len(f.units) == 0 {
		return 0
	}
	best := 0.0
	own := !paletteAlnum(token.at(0)) && !unicode.Is(unicode.So, token.at(0))
	for i := f.units.find(token, 0); i >= 0; i = f.units.find(token, i+1) {
		end := i + len(token)
		if f.starts[i] || own {
			if f.starts[end] || !paletteAlnum(f.units.at(end)) {
				return 1
			}
			for end < len(f.units) && paletteAlnum(f.units.at(end)) {
				end++
			}
			best = max(best, 0.7+0.2*float64(len(token))/float64(end-i))
		} else if midword && len(token) >= 4 && best == 0 {
			best = 0.3
		}
	}
	if best <= 0.3 && primary && f.joined(token) {
		return 0.6
	}
	if best > 0.3 || !typos || len(token) < 3 || !slices.ContainsFunc(token, func(c uint16) bool { return unicode.IsLetter(rune(c)) }) {
		return best
	}
	for i, starts := range f.starts {
		if !starts || f.units[i] != token[0] && !(len(token) > 3 && f.units[i] == token[1] && f.units.at(i+1) == rune(token[0])) {
			continue
		}
		end := i + 1
		for end < len(f.units) && paletteAlnum(f.units.at(end)) {
			end++
		}
		for _, size := range []int{len(token), len(token) - 1, len(token) + 1} {
			if len(token) <= 4 && size < len(token) || i+size > end {
				continue
			}
			if oneSearchEdit(token, f.units[i:i+size], len(token) <= 4 && size == len(token)) {
				return 0.45
			}
		}
	}
	return best
}

func (f paletteField) phrase(words []paletteUnits) (bool, bool) {
	first := words[0]
	own := !paletteAlnum(first.at(0)) && !unicode.Is(unicode.So, first.at(0))
	for i := f.units.find(first, 0); i >= 0; i = f.units.find(first, i+1) {
		if !f.starts[i] && !own {
			continue
		}
		end := i + len(first)
		for _, w := range words[1:] {
			next := end
			for paletteSpace(f.units.at(next)) {
				next++
			}
			if end == next || len(f.units)-next < len(w) || !slices.Equal(f.units[next:next+len(w)], w) {
				end = -1
				break
			}
			end = next + len(w)
		}
		if end >= 0 && (f.starts[end] || !paletteAlnum(f.units.at(end))) {
			return true, i == 0 && end == len(f.units)
		}
	}
	return false, false
}

var fillerWords = map[string]bool{"a": true, "an": true, "and": true, "for": true, "in": true, "of": true, "on": true, "the": true, "to": true, "with": true}

type titleQuality struct {
	quality                float64
	whole, strong, primary bool
}

func scorePaletteFields(query string, fields []paletteField, exact, typos, midword bool) titleQuality {
	names := strings.FieldsFunc(query, paletteSpace)
	if len(names) == 0 || len(fields) == 0 {
		return titleQuality{}
	}
	words := make([]paletteUnits, len(names))
	optional := false
	for i, v := range names {
		words[i] = unitsOf(v)
		optional = optional || !fillerWords[v]
	}
	if exact {
		var best, bonus float64
		primary := false
		for i, f := range fields {
			found, full := f.phrase(words)
			if !found {
				continue
			}
			best = max(best, f.weight)
			if i == 0 {
				primary = true
				if full {
					bonus = 0.5
				} else if len(words) > 1 {
					bonus = 0.25
				}
			}
		}
		return titleQuality{best + bonus, best >= 1, best > 0, primary}
	}
	out := titleQuality{whole: true, strong: true}
	count := 0
	for i, word := range words {
		best := 0.0
		strong := false
		for j, f := range fields {
			score := f.tokenScore(word, j == 0, midword && j == 0, typos)
			out.primary = out.primary || j == 0 && score > 0
			best = max(best, score*f.weight)
			strong = strong || score >= 0.7 && !f.context
		}
		if best == 0 {
			if optional && fillerWords[names[i]] {
				continue
			}
			return titleQuality{}
		}
		count++
		out.quality += best
		out.strong = out.strong && strong
		if fillerWords[names[i]] {
			out.whole = out.whole && optional
		} else {
			out.whole = out.whole && len(word) >= 3 && best >= 1
		}
	}
	out.quality /= float64(count)
	if fields[0].value == query {
		out.quality += 0.5
	} else if len(names) > 1 && strings.Contains(fields[0].value, query) {
		out.quality += 0.25
	}
	return out
}

var fullFlatBranch = regexp.MustCompile(`^t3-[a-f0-9]{8}$`)
var partialFlatBranch = regexp.MustCompile(`^t3-[a-f0-9]{1,8}$`)
var prPrefix = regexp.MustCompile(`^(?:pr|pull request|pull)[` + jsWhitespace + `]*(#?[0-9])`)

func stripThreadBranch(branch string) string {
	for _, p := range []string{"t3/", "t3code/"} {
		if rest, ok := strings.CutPrefix(branch, p); ok && rest != "" {
			r, _ := utf8.DecodeRuneInString(rest)
			if !paletteSpace(r) {
				return rest
			}
		}
	}
	if fullFlatBranch.MatchString(branch) {
		return branch[3:]
	}
	return branch
}

type paletteSubject struct {
	id              string
	fields          []paletteField
	hints, contexts []string
	refs            []string
	use             paletteUse
}

func paletteSubjectFor(t object, project, env string, use paletteUse) paletteSubject {
	id := rawString(t, "id")
	sub := paletteSubject{id: id, use: use, fields: []paletteField{newPaletteField(rawString(t, "title"), 1, false)}, refs: []string{id}}
	addPR := func(link object, title string) {
		if link == nil {
			return
		}
		n := fmt.Sprint(link["number"])
		sub.fields = append(sub.fields, newPaletteField("#"+n, 1, false))
		hint := "#" + n
		if title != "" {
			sub.fields = append(sub.fields, newPaletteField(title, 0.5, false))
			hint += " " + title
		}
		sub.hints = append(sub.hints, hint)
		sub.refs = append(sub.refs, rawString(link, "repository")+"#"+n, rawString(link, "url"))
	}
	addPR(asObject(t["branchPullRequest"]), "")
	links := arrayField(t, "pullRequests")
	if len(links) > 0 {
		var visible []object
		for _, v := range links {
			o := asObject(v)
			if o["source"] != "stack-dismissed" {
				visible = append(visible, o)
			}
		}
		date := func(o object) int64 {
			v := rawString(asObject(o["snapshot"]), "updatedAt")
			if v == "" {
				v = rawString(o, "linkedAt")
			}
			n, _ := legacyTime(v)
			return n
		}
		sort.SliceStable(visible, func(i, j int) bool { return date(visible[i]) > date(visible[j]) })
		for i, v := range visible {
			var title string
			if i < 3 {
				title = rawString(asObject(v["snapshot"]), "title")
			}
			addPR(v, title)
		}
	} else {
		addPR(asObject(t["linkedPullRequest"]), "")
	}
	if b := stripThreadBranch(rawString(t, "branch")); b != "" {
		sub.fields = append(sub.fields, newPaletteField(b, 0.6, false))
		sub.hints = append(sub.hints, b)
	}
	for _, name := range []string{project, env} {
		if name != "" {
			sub.fields = append(sub.fields, newPaletteField(name, 0.25, true))
			sub.hints = append(sub.hints, name)
			sub.contexts = append(sub.contexts, name)
		}
	}
	return sub
}
func hintHolds(values []string, query string, exact, typos bool) bool {
	for _, v := range values {
		if scorePaletteFields(query, []paletteField{newPaletteField(v, 1, false)}, exact, typos, false).quality > 0 {
			return true
		}
	}
	return false
}
func (s paletteSubject) match(original, fieldQuery string, exact, typos bool) titleQuality {
	q := scorePaletteFields(fieldQuery, s.fields, exact, typos, true)
	if q.quality == 0 {
		if jsLength(original) < 8 {
			return q
		}
		anywhere := strings.ContainsFunc(original, unicode.IsNumber)
		notCut := func(text string, end int) bool { return end >= len(text) || !unicode.IsDigit(rune(text[end])) }
		for _, v := range s.refs {
			if v == "" {
				continue
			}
			v = strings.ToLower(v)
			i := strings.Index(v, original)
			if !anywhere && i == 0 || anywhere && (i >= 0 && notCut(v, i+len(original)) || strings.HasPrefix(original, v) && notCut(original, len(v))) {
				return titleQuality{quality: 0.6, strong: true}
			}
		}
		return q
	}
	if !q.primary && strings.Contains(fieldQuery, " ") && !hintHolds(s.hints, fieldQuery, exact, typos) {
		var rest []string
		for _, word := range strings.Fields(fieldQuery) {
			if !hintHolds(s.contexts, word, false, typos) {
				rest = append(rest, word)
			}
		}
		r := strings.Join(rest, " ")
		if r == "" || r == fieldQuery || !hintHolds(s.hints, r, false, typos) {
			return titleQuality{}
		}
	}
	return q
}

func rankPaletteTitles(ctx context.Context, input string, subjects []paletteSubject, limit int) ([]string, error) {
	q := tokenizePaletteQuery(input)
	base := strings.Join(strings.FieldsFunc(foldPaletteText(normPaletteQuery(input)), paletteSpace), " ")
	field := stripThreadBranch(strings.TrimLeft(strings.TrimPrefix(prPrefix.ReplaceAllString(base, "${1}"), "#"), jsWhitespace))
	parts := strings.Split(field, " ")
	for i, s := range parts {
		if partialFlatBranch.MatchString(s) {
			parts[i] = s[3:]
		}
	}
	field = strings.Join(parts, " ")
	type ranked struct {
		id      string
		class   int
		quality titleQuality
		use     paletteUse
	}
	var matches []ranked
	for _, typos := range []bool{false, true} {
		matches = nil
		strong := false
		for _, s := range subjects {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			quality := s.match(base, field, q.exact, typos)
			if quality.quality <= 0 {
				continue
			}
			strong = strong || quality.strong
			class := 0
			switch {
			case quality.quality >= 1.5:
				class = 3
			case quality.quality >= 0.7:
				class = 2
			case quality.quality >= 0.4:
				class = 1
			}
			matches = append(matches, ranked{s.id, class, quality, s.use})
		}
		if strong {
			break
		}
	}
	sort.SliceStable(matches, func(i, j int) bool {
		a, b := matches[i], matches[j]
		exactAt := func(x ranked) float64 {
			if x.use.exact {
				return x.use.pick
			}
			return 0
		}
		c := cmp.Or(cmp.Compare(min(a.class, 2), min(b.class, 2)), cmp.Compare(exactAt(a), exactAt(b)), cmp.Compare(a.class, b.class), cmp.Compare(a.use.pick, b.use.pick))
		if c != 0 {
			return c > 0
		}
		if a.quality.whole != b.quality.whole {
			return a.quality.whole
		}
		return a.quality.quality*a.use.boost > b.quality.quality*b.use.boost
	})
	ids := make([]string, 0, min(len(matches), limit))
	for _, m := range matches[:min(len(matches), limit)] {
		ids = append(ids, m.id)
	}
	return ids, nil
}
