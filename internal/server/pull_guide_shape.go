package server

import (
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var guideHunk = regexp.MustCompile(`^@@ -([0-9]+)(?:,([0-9]+))? \+([0-9]+)(?:,([0-9]+))? @@`)

type guideFileSide struct{ path, side string }
type guideLines struct{ start, end int }

func guideHunks(patch string) map[guideFileSide][]guideLines {
	hunks := map[guideFileSide][]guideLines{}
	old, path := "", ""
	inHunks := false
	for line := range strings.SplitSeq(patch, "\n") {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			old, path, inHunks = "", "", false
		case !inHunks && (strings.HasPrefix(line, "--- ") || strings.HasPrefix(line, "+++ ")):
			token, _, _ := strings.Cut(line[4:], "\t")
			name := unquotePatchPath(token)
			if line[:3] == "---" {
				old = ""
				if p, ok := strings.CutPrefix(name, "a/"); ok {
					old = p
				}
			} else if p, ok := strings.CutPrefix(name, "b/"); ok {
				path = p
			} else {
				path = old
			}
		case path != "" && strings.HasPrefix(line, "@@ "):
			h := guideHunk.FindStringSubmatch(line)
			if h == nil {
				continue
			}
			inHunks = true
			for i, side := range []string{"old", "new"} {
				start, _ := strconv.Atoi(h[1+2*i])
				length := 1
				if h[2+2*i] != "" {
					length, _ = strconv.Atoi(h[2+2*i])
				}
				if length > 0 {
					k := guideFileSide{path, side}
					hunks[k] = append(hunks[k], guideLines{start, start + length - 1})
				}
			}
		}
	}
	return hunks
}

type guideExcerpt struct {
	guideFileSide
	guideLines
	caption string
}

func guideExcerpts(raw []any, changed map[string]bool, hunks map[guideFileSide][]guideLines) []guideExcerpt {
	var result []guideExcerpt
	for _, v := range raw {
		x := asObject(v)
		k := guideFileSide{rawString(x, "path"), str(x, "side")}
		if !changed[k.path] {
			continue
		}
		a, b := int(x["start"].(float64)), int(x["end"].(float64))
		lo, hi := min(a, b), max(a, b)
		e := guideExcerpt{guideFileSide: k, caption: rawString(x, "caption")}
		for _, h := range hunks[k] {
			if h.start <= hi && lo <= h.end {
				if e.start == 0 {
					e.start = max(lo, h.start)
				}
				e.end = min(hi, h.end)
			}
		}
		if e.start == 0 {
			continue
		}
		first := -1
		var caption string
		merged := e
		out := result[:0]
		for _, other := range result {
			if k != other.guideFileSide || other.start > e.end+1 || e.start > other.end+1 {
				out = append(out, other)
				continue
			}
			if first < 0 {
				first = len(out)
				out = append(out, other)
			}
			merged.start = min(merged.start, other.start)
			merged.end = max(merged.end, other.end)
			if caption == "" {
				caption = other.caption
			}
		}
		result = out
		if first < 0 {
			result = append(result, e)
		} else {
			if caption != "" {
				merged.caption = caption
			}
			result[first] = merged
		}
	}
	for i := range result {
		result[i].end = min(result[i].end, result[i].start+24)
	}
	return result
}

func normalizeGuide(generated object, names, patch string) object {
	files := strings.Split(strings.TrimSuffix(names, "\x00"), "\x00")
	changed, placed := map[string]bool{}, map[string]bool{}
	for _, f := range files {
		if f != "" {
			changed[f] = true
		}
	}
	hunks := guideHunks(patch)
	stops := []object{}
	for _, v := range arrayField(generated, "stops") {
		stop := maps.Clone(asObject(v))
		if strings.Trim(str(stop, "title"), jsWhitespace) == "" {
			continue
		}
		if str(asObject(stop["attention"]), "note") == "" {
			stop["attention"] = nil
		}
		excerpts := guideExcerpts(arrayField(stop, "excerpts"), changed, hunks)
		xs := []object{}
		for _, x := range excerpts {
			placed[x.path] = true
			xs = append(xs, object{"path": x.path, "side": x.side, "start": x.start, "end": x.end, "caption": x.caption})
		}
		notes := []any{}
		for _, v := range arrayField(stop, "notes") {
			n := asObject(v)
			line := int(n["line"].(float64))
			if str(n, "title") != "" && slices.ContainsFunc(excerpts, func(e guideExcerpt) bool { return e.path == rawString(n, "path") && e.start <= line && line <= e.end }) {
				notes = append(notes, v)
			}
		}
		qs := slices.DeleteFunc(slices.Clone(arrayField(stop, "questions")), func(q any) bool { return strings.Trim(q.(string), jsWhitespace) == "" })
		stop["excerpts"], stop["notes"], stop["questions"] = xs, notes, qs
		stops = append(stops, stop)
	}
	for _, stop := range stops {
		fs := []object{}
		for _, v := range arrayField(stop, "files") {
			f := asObject(v)
			p := rawString(f, "path")
			if !placed[p] && changed[p] {
				entry := object{"path": p}
				if str(f, "note") != "" {
					entry["note"] = f["note"]
				}
				fs = append(fs, entry)
			}
		}
		for _, f := range fs {
			placed[rawString(f, "path")] = true
		}
		stop["files"] = fs
	}
	rest := []object{}
	for _, f := range files {
		if changed[f] && !placed[f] {
			rest = append(rest, object{"path": f})
		}
	}
	if len(rest) > 0 {
		stops = append(stops, object{"title": "Other files", "summary": "Changed files the tour does not otherwise cover.", "attention": nil, "excerpts": []any{}, "files": rest, "notes": []any{}, "questions": []any{}})
	}
	return object{"stops": stops}
}
