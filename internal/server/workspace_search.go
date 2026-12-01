package server

import (
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

type fileMatch struct {
	score, end int
	ok         bool
}

// Score the best local alignment, keeping only the preceding row. The matcher
// charges gap opening at a matching cell and gap extension at every other cell.
func alignName(value, query string) fileMatch {
	h, n := []rune(strings.ToLower(value)), []rune(query)
	last, next := make([]int, len(h)+1), make([]int, len(h)+1)
	lcs, lcNext := make([]int, len(h)+1), make([]int, len(h)+1)
	for i, c := range n {
		for j, v := range h {
			score := last[j] - 6
			if c == v {
				score = last[j] + 12
				if j == 0 {
					score += 12
				} else if h[j-1] < 128 && !unicode.IsLetter(h[j-1]) && !unicode.IsDigit(h[j-1]) {
					score += 4
				}
			}
			up, left := 1, 1
			if i > 0 && n[i-1] == v {
				up = 5
			}
			if j > 0 && h[j-1] == c {
				left = 5
			}
			next[j+1] = max(0, score, last[j+1]-up, next[j]-left)
			if c == v {
				lcNext[j+1] = lcs[j] + 1
			} else {
				lcNext[j+1] = max(lcNext[j], lcs[j+1])
			}
		}
		last, next = next, last
		lcs, lcNext = lcNext, lcs
	}
	res := fileMatch{ok: len(n)-lcs[len(h)] <= min(6, max(2, len(query)/4))}
	for j, x := range last[1:] {
		if x > res.score {
			res.score, res.end = x, j
		}
	}
	if query == value {
		res.score += 8
	}
	return res
}
func modifiedFiles(root string) map[string]bool {
	out, exit, _ := workspaceGit(root, "", 16<<20, "status", "--porcelain=v1", "-z", "--untracked-files=all", "--", ".")
	paths := map[string]bool{}
	if exit != 0 {
		return paths
	}
	fields := strings.Split(out, "\x00")
	for i := 0; i < len(fields); i++ {
		p := fields[i]
		if len(p) < 4 {
			continue
		}
		if strings.ContainsAny(p[:2], "AMR?") {
			paths[p[3:]] = true
		}
		if strings.ContainsAny(p[:2], "RC") {
			i++
		}
	}
	return paths
}
func rankedName(entry workspaceEntry, parts []string, dirty bool) (int, bool) {
	if len(parts) == 0 {
		return 0, true
	}
	value, name := entry.path, filepath.Base(entry.path)
	file := entry.kind == "file"
	if !file {
		// The picker scores directory paths with their trailing separator.
		value += "/"
		name += "/"
	}
	total := 0
	var main fileMatch
	for i, q := range parts {
		m := alignName(value, q)
		if !m.ok {
			return 0, false
		}
		total += m.score
		if i == 0 {
			main = m
		}
	}
	score := total / len(parts)
	needle := parts[0]
	native := max(0, main.end-len([]rune(needle))+1) >= len([]rune(value))-len([]rune(name))
	bonus := 0
	if strings.EqualFold(name, needle) {
		bonus = score / 5 * 2
	} else if native {
		bonus = score / 6
		if file {
			bonus = min(bonus, 30)
		}
	} else if file && !strings.Contains(needle, "/") {
		m := alignName(name, needle)
		if m.ok {
			maximum := max(1, len(needle)*16)
			bonus = min(30, score/6) * min(m.score, maximum) / maximum
		}
	}
	if file && strings.Contains(needle, "/") {
		v := strings.ToLower(entry.path)
		n := 0
		for n < min(len(needle), len(v)) && needle[len(needle)-1-n] == v[len(v)-1-n] {
			n++
		}
		if n > 10 && n*100/len(needle) >= 30 {
			bonus += score * (n * 100 / len(needle)) / 100
		}
	}
	if dirty && file {
		bonus += score * 15 / 100
	}
	return score + bonus, true
}
func linkMatch(path, query string) int {
	if query == "" {
		return 0
	}
	value := []rune(strings.ToLower(path))
	q := []rune(query)
	j, first := 0, -1
	for i, c := range value {
		if c != q[j] {
			continue
		}
		if first < 0 {
			first = i
		}
		j++
		if j == len(q) {
			return first*2 + (i-first+1-len(q))*4 + min(64, len(value)-len(q))
		}
	}
	return math.MaxInt
}

type rankedPath struct {
	workspaceEntry
	score  int
	binary bool
}

func searchOrder(a, b rankedPath) int {
	if a.score != b.score {
		return b.score - a.score
	}
	if a.kind != b.kind {
		if a.kind == "file" {
			return -1
		}
		return 1
	}
	if a.binary != b.binary {
		if a.binary {
			return 1
		}
		return -1
	}
	if n := strings.Count(a.path, "/") - strings.Count(b.path, "/"); n != 0 {
		return n
	}
	return strings.Compare(a.path, b.path)
}
func (r entriesInput) searchNames(entries []workspaceEntry, query, kind string, imageOnly bool, dirty map[string]bool) []object {
	var parts []string
	var patterns []*regexp.Regexp
	for _, p := range strings.Fields(strings.TrimSuffix(query, "/")) {
		if strings.ContainsAny(p, "*?{") {
			pattern := compileWorkspaceGlob(p, !strings.Contains(p, "/"), true)
			if pattern == nil {
				return nil
			}
			patterns = append(patterns, pattern)
		} else if len(p) >= 2 {
			parts = append(parts, p)
		}
	}
	var indexed, links []rankedPath
	for _, entry := range entries {
		if kind != "" && entry.kind != kind || imageOnly && (entry.kind != "file" || !previewImage(entry.path)) {
			continue
		}
		if entry.link {
			if n := linkMatch(entry.path, query); n != math.MaxInt {
				links = append(links, rankedPath{workspaceEntry: entry, score: n})
			}
			continue
		}
		matches := true
		for _, glob := range patterns {
			if !glob.MatchString(byteString(strings.ToLower(entry.path))) {
				matches = false
				break
			}
		}
		if !matches {
			continue
		}
		score, ok := rankedName(entry, parts, dirty[entry.path])
		if ok {
			indexed = append(indexed, rankedPath{entry, score, binaryExtension(entry.path)})
		}
	}
	slices.SortStableFunc(indexed, searchOrder)
	slices.SortStableFunc(links, func(a, b rankedPath) int { return a.score - b.score })
	out := []object{}
	for _, v := range indexed {
		cost := linkMatch(v.path, query)
		for len(links) > 0 && links[0].score < cost {
			out = append(out, links[0].record())
			links = links[1:]
		}
		out = append(out, v.record())
	}
	for _, v := range links {
		out = append(out, v.record())
	}
	return out
}

func (r entriesInput) nameSearch(p object) (object, error) {
	entries, e := r.index()
	if e != nil {
		return nil, e
	}
	query := strings.TrimLeft(strings.ToLower(r.query), "@./")
	query = strings.ReplaceAll(query, "[", "")
	kind := rawString(p, "kind")
	imageOnly := p["imageOnly"] == true
	dirty := modifiedFiles(r.root)
	matches := r.searchNames(entries, query, kind, imageOnly, dirty)
	if len(matches) == 0 && strings.Contains(query, "{") {
		matches = r.searchNames(entries, strings.ReplaceAll(query, "{", ""), kind, imageOnly, dirty)
	}
	if kind != "directory" && !imageOnly {
		matches = r.nestedWorktreeMatches(matches)
	}
	if matches == nil {
		matches = []object{}
	}
	return object{"entries": matches[:min(len(matches), r.limit)], "truncated": len(matches) > r.limit}, nil
}
func (r entriesInput) nestedWorktreeMatches(matches []object) []object {
	q := strings.ReplaceAll(strings.Trim(r.query, jsWhitespace), `\`, "/")
	if !strings.Contains(q, "/") || strings.HasSuffix(q, "/") || strings.HasPrefix(q, "/") || winDrive.MatchString(q) || slices.Contains(strings.Split(q, "/"), "..") {
		return matches
	}
	for _, v := range matches[:min(r.limit, len(matches))] {
		p := rawString(v, "path")
		if v["kind"] == "file" && (p == q || strings.HasSuffix(p, "/"+q)) {
			return matches
		}
	}
	data, code, _ := workspaceGit(r.root, "", 4<<20, "worktree", "list", "--porcelain", "-z")
	if code != 0 {
		data, code, _ = workspaceGit(r.root, "", 4<<20, "worktree", "list", "--porcelain")
		data = strings.ReplaceAll(data, "\n", "\x00")
	}
	if code != 0 {
		return matches
	}
	root := realOrClean(r.root)
	extra := []object{}
	for _, rec := range strings.Split(data, "\x00\x00") {
		fields := strings.Split(rec, "\x00")
		w, ok := strings.CutPrefix(fields[0], "worktree ")
		if !ok || w == root || !inDirectory(root, w) || slices.ContainsFunc(fields, func(f string) bool { return strings.HasPrefix(f, "prunable") }) {
			continue
		}
		rel, _ := filepath.Rel(root, w)
		path := filepath.ToSlash(rel) + "/" + q
		if i, e := os.Stat(filepath.Join(root, path)); e == nil && i.Mode().IsRegular() {
			extra = append(extra, object{"path": path, "kind": "file"})
		}
	}
	return append(extra, matches...)
}
