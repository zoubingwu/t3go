package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

type reviewStat struct {
	Path     string  `json:"path"`
	Previous *string `json:"previousPath"`
	Change   string  `json:"changeType,omitempty"`
	Add      int     `json:"additions"`
	Del      int     `json:"deletions"`
}

func parseReviewStats(raw string) []reviewStat {
	files := []reviewStat{}
	fields := strings.Split(raw, "\x00")
	changes := map[string]string{}
	for i := 0; i < len(fields); i++ {
		field := fields[i]
		if strings.HasPrefix(field, ":") {
			code := field[strings.LastIndexByte(field, ' ')+1:]
			kind := "change"
			switch {
			case code == "A":
				kind = "new"
			case code == "D":
				kind = "deleted"
			case strings.HasPrefix(code, "R"):
				kind = "rename-changed"
				if code == "R100" {
					kind = "rename-pure"
				}
				i++
			}
			i++
			if i < len(fields) {
				changes[fields[i]] = kind
			}
			continue
		}
		stat := strings.SplitN(field, "\t", 3)
		if len(stat) != 3 {
			continue
		}
		path := stat[2]
		var prev *string
		if path == "" {
			if i+2 >= len(fields) {
				break
			}
			prev = &fields[i+1]
			path = fields[i+2]
			i += 2
		}
		add, _ := strconv.Atoi(stat[0])
		del, _ := strconv.Atoi(stat[1])
		files = append(files, reviewStat{path, prev, changes[path], add, del})
	}
	return files
}

type reviewPatch struct {
	diff      string
	files     []reviewStat
	truncated bool
}

func (p reviewPatch) source(id, kind, title string, base, head any, deferred bool) object {
	files := p.files
	if files == nil {
		files = []reviewStat{}
	}
	raw, _ := json.Marshal([]any{p.diff, files})
	bytes, _ := legacyJSONStringify(raw)
	hash := sha256.Sum256([]byte(bytes))
	o := object{"id": id, "kind": kind, "title": title, "baseRef": base, "headRef": head, "diff": p.diff, "diffHash": hex.EncodeToString(hash[:]), "truncated": p.truncated}
	if p.files != nil {
		o["files"] = p.files
		if deferred {
			o["patchesDeferred"] = true
		}
	}
	return o
}
func reviewDiffArgs(ignore bool) []string {
	args := []string{"-c", "diff.suppressBlankEmpty=false", "diff", "--find-renames", "--no-color", "--no-ext-diff", "--no-textconv", "--submodule=short", "--src-prefix=a/", "--dst-prefix=b/"}
	if ignore {
		args = append(args, "--ignore-all-space")
	}
	return args
}

type reviewReader struct {
	ctx   context.Context
	root  string
	input reviewInput
	paths []string
}

func (r reviewReader) diff(idx reviewIndex, refs []string, commit, deferPatch bool) (reviewPatch, error) {
	p := reviewPatch{files: []reviewStat{}}
	if len(refs) == 0 {
		return p, nil
	}
	args := func(flags ...string) []string {
		a := append(reviewDiffArgs(r.input.ignore), flags...)
		a = append(a, refs...)
		return append(append(a, "--"), r.paths...)
	}
	stat := args("--raw", "--numstat", "-z")
	op := "getReviewDiffPreview."
	name := "stat"
	if commit {
		name = "commitStat"
	}
	o, e := reviewGit(r.ctx, r.root, op+name, idx.options(reviewMetaLimit), false, stat...)
	if e != nil && !commit && o.code > 0 {
		diag := strings.ToLower(o.stderr)
		unborn := strings.Contains(diag, "bad revision 'head'") || (strings.Contains(diag, "unknown revision") && strings.Contains(diag, "path not in the working tree"))
		if refs[0] == "HEAD" && unborn {
			refs = []string{gitRead(r.ctx, r.root, "hash-object", "-t", "tree", "--stdin")}
			o, e = reviewGit(r.ctx, r.root, op+"unbornStat", idx.options(reviewMetaLimit), false, args("--raw", "--numstat", "-z")...)
		} else {
			err := reviewError(op+"stat", r.root, "git diff --numstat", "Could not read complete diff statistics.")
			err.value["exitCode"] = o.code
			return p, err
		}
	}
	if e != nil {
		return p, e
	}
	p.files = parseReviewStats(o.stdout)
	if deferPatch || (!commit && len(p.files) == 0) {
		return p, nil
	}
	limit := 120000
	if r.input.fileKind != "" {
		limit = reviewFileLimit
	}
	name = "patch"
	if commit {
		name = "commitPatch"
	}
	o, e = reviewGit(r.ctx, r.root, op+name, idx.options(limit), true, args("--patch")...)
	p.diff = o.stdout
	p.truncated = o.outputClipped
	return p, e
}
func reviewNull(s string) any {
	if s == "" {
		return nil
	}
	return s
}

type reviewTracked struct {
	key                 reviewInput
	added               time.Time
	token, root, branch string
	base                reviewBase
	dirty, compared     reviewPatch
}
type reviewCache struct {
	mu      sync.Mutex
	entries []reviewTracked
}

func (c *reviewCache) take(r reviewInput) (reviewTracked, bool) {
	if r.token == "" || r.tracked || r.fileKind != "" || r.sha != "" {
		return reviewTracked{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	r.merge = ""
	token := r.token
	r.token = ""
	for i, entry := range c.entries {
		if entry.token == token {
			c.entries = slices.Delete(c.entries, i, i+1)
			return entry, time.Since(entry.added) <= 30*time.Second && entry.key == r
		}
	}
	return reviewTracked{}, false
}
func (c *reviewCache) put(r reviewInput, root, branch string, b reviewBase, dirty, compared reviewPatch) string {
	r.tracked = false
	r.token = ""
	r.merge = ""
	token := uuid.NewString()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= 16 {
		c.entries = slices.Delete(c.entries, 0, 1)
	}
	c.entries = append(c.entries, reviewTracked{r, time.Now(), token, root, branch, b, dirty, compared})
	return token
}

func (s *Server) reviewPreview(ctx context.Context, root string, r reviewInput) (object, error) {
	out := object{"cwd": r.cwd, "generatedAt": now(), "sources": []object{}}
	if root == "" {
		return out, nil
	}
	if r.kind != "" && r.fileKind != "" && r.kind != r.fileKind {
		return nil, reviewError("getReviewDiffPreview", r.cwd, "git diff", "Review source selectors must agree.")
	}
	reader := reviewReader{ctx: ctx, root: root, input: r}
	deferred := r.meta && r.fileKind == ""
	if r.fileKind != "" {
		reader.paths = []string{":(top,literal)" + r.path}
		if r.previous != "" {
			reader.paths = append(reader.paths, ":(top,literal)"+r.previous)
		}
	}
	if r.sha != "" || r.fileKind == "commit" {
		return reader.commitPreview(out, deferred)
	}
	kind := r.fileKind
	if kind == "" {
		kind = r.kind
	}
	cached, hit := s.reviewCache.take(r)
	branch := ""
	b := reviewBase{name: r.base}
	switch {
	case hit:
		root = cached.root
		reader.root = root
		branch = cached.branch
		b = cached.base
	case kind == "working-tree":
	case r.fileKind == "branch-range" && r.merge != "":
		b.ref = r.merge
	default:
		branch = reviewHead(ctx, root)
		var e error
		b, e = mergeReviewBase(ctx, root, branch, r.base)
		if e != nil {
			return nil, e
		}
	}
	idx := reviewIndex{}
	indexed := false
	if !r.tracked && r.fileKind != "" && r.change != "" && r.change != "new" {
		ref := "HEAD"
		if kind == "branch-range" {
			ref = b.ref
		}
		if ref != "" {
			stat, e := reader.diff(idx, []string{ref}, false, true)
			if e != nil {
				return nil, e
			}
			indexed = slices.ContainsFunc(stat.files, func(f reviewStat) bool { return f.Path == r.path && f.Change != "" && f.Change != "deleted" })
		}
	}
	if !r.tracked && !indexed {
		var e error
		idx, e = prepareReviewIndex(ctx, root, reader.paths, r.path)
		if e != nil {
			return nil, e
		}
		defer idx.close()
	}
	dirty, compared := cached.dirty, cached.compared
	if !hit || idx.path != "" || idx.omitted {
		read := func(ref string) (reviewPatch, error) {
			if ref == "" {
				return reviewPatch{files: []reviewStat{}}, nil
			}
			p, e := reader.diff(idx, []string{ref}, false, deferred && !idx.omitted)
			if idx.omitted {
				p.files = nil
				p.truncated = true
			}
			return p, e
		}
		dirtyRef := "HEAD"
		if kind == "branch-range" {
			dirtyRef = ""
		}
		var e error
		if dirty, e = read(dirtyRef); e != nil {
			return nil, e
		}
		compared = dirty
		if b.ref != dirtyRef {
			if compared, e = read(b.ref); e != nil {
				return nil, e
			}
		}
	}
	if r.tracked {
		out["incomplete"] = true
		if r.fileKind == "" && dirty.files != nil && compared.files != nil {
			out["completionToken"] = s.reviewCache.put(r, root, branch, b, dirty, compared)
		}
	}
	head := branch
	if head == "" {
		head = "HEAD"
	}
	title := "Changes"
	if b.name != "" {
		title += " vs " + b.name
	}
	sources := []object{}
	if r.kind != "branch-range" {
		sources = append(sources, dirty.source("working-tree", "working-tree", "Uncommitted", "HEAD", nil, deferred))
	}
	if r.kind != "working-tree" {
		o := compared.source("branch-range", "branch-range", title, reviewNull(b.name), head, deferred)
		if b.ref != "" {
			o["mergeBase"] = b.ref
		}
		sources = append(sources, o)
	}
	out["sources"] = sources
	return out, nil
}

func (reader reviewReader) commitPreview(out object, deferred bool) (object, error) {
	ctx, root, r := reader.ctx, reader.root, reader.input
	if r.sha == "" || (r.fileKind != "" && r.fileKind != "commit") {
		return nil, reviewError("reviewCommit", root, "git cat-file", "Selected commit request is invalid.")
	}
	parent, e := reviewCommit(ctx, root, r.sha)
	if e != nil {
		return nil, e
	}
	sha := strings.ToLower(r.sha)
	subject, e := reviewGit(ctx, root, "readReviewCommitMessage", gitOptions{limit: 8192}, true, "show", "-s", "--no-notes", "--no-show-signature", "--format=%B", sha)
	if e != nil {
		return nil, e
	}
	diff, e := reader.diff(reviewIndex{}, []string{parent, sha}, true, deferred)
	if e != nil {
		return nil, e
	}
	source := diff.source(sha, "commit", "Commit "+sha[:7], parent, sha, deferred)
	title, _, _ := strings.Cut(subject.stdout, "\n")
	if v := strings.Trim(utf16Prefix(title, 300), jsWhitespace); v != "" {
		source["commitSubject"] = v
	}
	out["sources"] = []object{source}
	return out, nil
}
