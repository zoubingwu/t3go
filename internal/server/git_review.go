package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/text/encoding/simplifiedchinese"
)

const reviewFileLimit = 1 << 20
const reviewMetaLimit = 16 << 20

var reviewSHA = regexp.MustCompile("(?i)^(?:[0-9a-f]{40}|[0-9a-f]{64})$")
var reviewBasePattern = regexp.MustCompile("^(?:[0-9a-f]{40}|[0-9a-f]{64}|HEAD)$")
var reviewKinds = []string{"working-tree", "branch-range", "commit"}
var reviewChanges = []string{"change", "rename-pure", "rename-changed", "new", "deleted"}

type reviewInput struct {
	cwd, base, head, merge, sha, kind, change, path, previous, token string
	fileKind                                                         string
	ignore, tracked, meta                                            bool
}

func reviewLiteral(p object, key string, values []string) (string, error) {
	v, ok := p[key]
	if !ok {
		return "", fmt.Errorf("Missing key\n  at [%q]", key)
	}
	if s, ok := v.(string); ok && slices.Contains(values, s) {
		return s, nil
	}
	return "", fmt.Errorf("Expected \"%s\"\n  at [%q]", strings.Join(values, "\" | \""), key)
}
func reviewRef(p object, key string, required bool) (string, error) {
	if v, ok := p[key]; !ok && required {
		return "", fmt.Errorf("Missing key\n  at [%q]", key)
	} else if v == nil {
		return "", nil
	}
	v, ok := p[key].(string)
	if !ok {
		return "", fmt.Errorf("Expected string | null\n  at [%q]", key)
	}
	v = strings.Trim(v, refWhitespace)
	if v == "" {
		return "", fmt.Errorf("Expected a non-blank string\n  at [%q]", key)
	}
	return v, nil
}
func (r *reviewInput) parseFile(p object) error {
	var e error
	if r.path, e = inputString(p, "path", false, true, 0); e != nil {
		return e
	}
	if v, ok := p["previousPath"]; !ok {
		return fmt.Errorf("Missing key\n  at [\"previousPath\"]")
	} else if v != nil {
		if _, ok := v.(string); !ok {
			return fmt.Errorf("Expected string | null\n  at [\"previousPath\"]")
		}
		if r.previous, e = inputString(p, "previousPath", false, true, 0); e != nil {
			return e
		}
	}
	if r.fileKind, e = reviewLiteral(p, "sourceKind", reviewKinds); e != nil {
		return e
	}
	if _, ok := p["changeType"]; ok {
		r.change, e = reviewLiteral(p, "changeType", reviewChanges)
	}
	return e
}
func parseReviewInput(tag string, p object) (r reviewInput, e error) {
	if r.cwd, e = inputString(p, "cwd", true, true, 0); e != nil {
		return
	}
	if tag == "review.getDiffFileContents" {
		if r.kind, e = reviewLiteral(p, "sourceKind", reviewKinds); e != nil {
			return
		}
		if r.change, e = reviewLiteral(p, "changeType", reviewChanges); e != nil {
			return
		}
		if r.base, e = reviewRef(p, "baseRef", true); e != nil {
			return
		}
		if r.head, e = reviewRef(p, "headRef", true); e != nil {
			return
		}
		if r.previous, e = inputString(p, "oldPath", false, true, 0); e != nil {
			return
		}
		r.path, e = inputString(p, "newPath", false, true, 0)
		return
	}
	if r.base, e = reviewRef(p, "baseRef", false); e != nil || tag == "review.getBranchCommits" {
		return
	}
	if _, ok := p["mergeBase"]; ok {
		if r.merge, e = inputString(p, "mergeBase", false, false, 0); e != nil {
			return
		}
		if !reviewBasePattern.MatchString(r.merge) {
			e = fmt.Errorf("Expected a string matching the RegExp %s\n  at [\"mergeBase\"]", reviewBasePattern)
			return
		}
	}
	if r.sha, e = optionalString(p, "commitSha", true, 0); e != nil {
		return
	}
	flag := func(key string) (bool, error) {
		v, ok := p[key]
		if !ok {
			return false, nil
		}
		b, ok := v.(bool)
		if !ok {
			return false, fmt.Errorf("Expected boolean\n  at [%q]", key)
		}
		return b, nil
	}
	if r.ignore, e = flag("ignoreWhitespace"); e != nil {
		return
	}
	if _, ok := p["sourceKind"]; ok {
		if r.kind, e = reviewLiteral(p, "sourceKind", reviewKinds[:2]); e != nil {
			return
		}
	}
	if r.tracked, e = flag("trackedOnly"); e != nil {
		return
	}
	if _, ok := p["completionToken"]; ok {
		if r.token, e = inputString(p, "completionToken", false, false, 0); e != nil {
			return
		}
	}
	if r.meta, e = flag("metadataOnly"); e != nil {
		return
	}
	if v, ok := p["file"]; ok {
		f, ok := v.(object)
		if !ok {
			e = fmt.Errorf("Expected object\n  at [\"file\"]")
			return
		}
		if err := r.parseFile(f); err != nil {
			e = errors.New(strings.Replace(err.Error(), "\n  at [", "\n  at [\"file\"][", 1))
		}
	}
	return
}

func reviewError(op, cwd, cmd, detail string) *rpcFailure {
	return &rpcFailure{object{"_tag": "GitCommandError", "operation": "GitVcsDriver." + op, "command": cmd, "cwd": cwd, "detail": detail}}
}
func reviewPath(path string) (string, error) {
	full := absDir(path)
	v, e := filepath.EvalSymlinks(full)
	if errors.Is(e, os.ErrNotExist) {
		return full, nil
	}
	if e != nil {
		return "", &rpcFailure{object{"_tag": "VcsRepositoryDetectionError", "operation": "ReviewService.assertWorkspaceBoundCwd.canonicalizePath", "cwd": full, "detail": "Failed to resolve a path while validating the review workspace.", "cause": reviewFileCause(e, "realPath", full)}}
	}
	return v, nil
}
func (s *Server) reviewCall(ctx context.Context, tag string, r reviewInput) (object, error) {
	candidate, e := reviewPath(r.cwd)
	if e != nil {
		return nil, e
	}
	configRoot, e := reviewPath(s.Cwd)
	if e != nil {
		return nil, e
	}
	if !inDirectory(configRoot, candidate) && !s.knownWorkspace(candidate) {
		subject := map[string]string{"review.getBranchCommits": "commit list", "review.getDiffPreview": "diff preview", "review.getDiffFileContents": "diff file contents"}[tag]
		return nil, &rpcFailure{object{"_tag": "VcsRepositoryDetectionError", "operation": "ReviewService." + strings.TrimPrefix(tag, "review."), "cwd": r.cwd, "detail": "Review " + subject + " cwd must stay within the configured workspace root."}}
	}
	root := gitRead(ctx, r.cwd, "rev-parse", "--show-toplevel")
	switch tag {
	case "review.getBranchCommits":
		return reviewCommits(ctx, root, r.base)
	case "review.getDiffPreview":
		return s.reviewPreview(ctx, root, r)
	default:
		if root == "" {
			return nil, &rpcFailure{object{"_tag": "VcsUnsupportedOperationError", "operation": "ReviewService.getDiffFileContents", "kind": "unknown", "detail": "Unchanged diff expansion currently requires a Git repository."}}
		}
		return s.reviewContents(ctx, root, r)
	}
}

func reviewGitText(s string, clipped bool) string {
	if utf8.ValidString(s) {
		return s
	}
	var text strings.Builder
	for len(s) > 0 {
		i := strings.IndexAny(s, "\x00\n")
		if i < 0 {
			i = len(s)
		} else {
			i++
		}
		line := s[:i]
		s = s[i:]
		if clipped && s == "" {
			for j := max(0, len(line)-3); j < len(line); j++ {
				if utf8.RuneStart(line[j]) && !utf8.FullRuneInString(line[j:]) && utf8.ValidString(line[:j]) {
					line = line[:j] + "�"
					break
				}
			}
		}
		if !utf8.ValidString(line) {
			v, _ := simplifiedchinese.GB18030.NewDecoder().String(line)
			if !strings.ContainsRune(v, '�') {
				line = v
			} else {
				line = string([]rune(line))
			}
		}
		text.WriteString(line)
	}
	return text.String()
}
func reviewGit(ctx context.Context, cwd, op string, opt gitOptions, truncate bool, args ...string) (gitOutput, error) {
	o := gitExec(ctx, cwd, 30*time.Second, opt, args...)
	if o.timedOut {
		e := reviewError(op, cwd, "git", "Git command timed out.")
		e.value["argumentCount"] = len(args)
		return o, e
	}
	o.stdout = reviewGitText(o.stdout, o.outputClipped)
	if o.outputClipped && !truncate {
		e := reviewError(op, cwd, "git", fmt.Sprintf("Git output exceeded %d bytes and was truncated.", opt.limit))
		e.value["argumentCount"] = len(args)
		e.value["outputLength"] = o.outputBytes
		return o, e
	}
	if o.code != 0 {
		return o, o.failure("GitVcsDriver."+op, cwd, "Git command exited with a non-zero status.", len(args))
	}
	return o, nil
}

type reviewBase struct{ name, ref string }

func existingReviewBase(ctx context.Context, cwd, branch string, allowCurrent bool) reviewBase {
	read := func(args ...string) string { return gitRead(ctx, cwd, args...) }
	exists := func(ref string) bool {
		return gitRun(ctx, cwd, 5*time.Second, "show-ref", "--verify", "--quiet", ref).code == 0
	}
	tracked := func(name string) reviewBase {
		ref := read("rev-parse", "--symbolic-full-name", "--end-of-options", name+"@{upstream}")
		if short, ok := strings.CutPrefix(ref, "refs/remotes/"); ok {
			return reviewBase{short, ref}
		}
		return reviewBase{}
	}
	key := "branch." + branch + "."
	full := read("config", "--get", key+"t3-merge-base-ref")
	if (strings.HasPrefix(full, "refs/heads/") || strings.HasPrefix(full, "refs/remotes/")) && exists(full) {
		name := strings.TrimPrefix(full, "refs/remotes/")
		if exists("refs/heads/" + name) {
			name = full
		}
		return reviewBase{name, full}
	}
	configured := read("config", "--get", key+"t3-merge-base")
	if configured == "" {
		configured = read("config", "--get", key+"gh-merge-base")
	}
	if configured != "" {
		ref := comparisonRef(ctx, cwd, configured)
		if ref != "" {
			if ref != configured && exists("refs/heads/"+configured) {
				return reviewBase{"refs/heads/" + configured, "refs/heads/" + configured}
			}
			return reviewBase{configured, ref}
		}
		if configured != branch {
			if base := tracked(configured); base.ref != "" {
				return base
			}
		}
	}
	remotes := strings.Split(read("remote"), "\n")
	remote := remotes[0]
	if slices.Contains(remotes, "origin") {
		remote = "origin"
	}
	prefix := "refs/remotes/" + remote + "/"
	def := ""
	if remote != "" {
		def = strings.TrimPrefix(read("rev-parse", "--verify", "--quiet", "--symbolic-full-name", prefix+"HEAD"), prefix)
	}
	for _, v := range []string{configured, def, "main", "master"} {
		name := strings.TrimPrefix(v, "origin/")
		if name == v && remote != "" {
			name = strings.TrimPrefix(name, remote+"/")
		}
		if name == "" {
			continue
		}
		if name == branch {
			if !allowCurrent {
				continue
			}
			if b := tracked(name); b.ref != "" {
				return b
			}
		}
		if remote != "" && exists(prefix+name) {
			return reviewBase{remote + "/" + name, prefix + name}
		}
		if name != branch && exists("refs/heads/"+name) {
			return reviewBase{name, "refs/heads/" + name}
		}
	}
	return reviewBase{}
}
func comparisonRef(ctx context.Context, cwd, name string) string {
	ref := name
	switch {
	case strings.HasPrefix(ref, "refs/heads/"), strings.HasPrefix(ref, "refs/remotes/"):
	case strings.Contains(ref, "/") && !strings.HasPrefix(ref, "refs/"):
		ref = "refs/remotes/" + ref
	default:
		return ""
	}
	if gitRun(ctx, cwd, 5*time.Second, "show-ref", "--verify", "--quiet", ref).code == 0 {
		return ref
	}
	return ""
}
func mergeReviewBase(ctx context.Context, cwd, branch, explicit string) (reviewBase, error) {
	b := reviewBase{}
	if explicit != "" {
		ref := comparisonRef(ctx, cwd, explicit)
		if ref == "" {
			ref = explicit
			if !strings.HasPrefix(ref, "refs/") && gitRun(ctx, cwd, 5*time.Second, "show-ref", "--verify", "--quiet", "refs/heads/"+ref).code == 0 {
				ref = "refs/heads/" + ref
			}
		}
		b = reviewBase{explicit, ref}
	} else if branch != "" {
		b = existingReviewBase(ctx, cwd, branch, true)
	}
	if b.ref == "" {
		return reviewBase{"", "HEAD"}, nil
	}
	o := gitRun(ctx, cwd, 5*time.Second, "merge-base", "--end-of-options", b.ref, "HEAD")
	if o.code == 0 && strings.TrimSpace(o.stdout) != "" {
		b.ref = strings.TrimSpace(o.stdout)
		return b, nil
	}
	if explicit == "" && gitRead(ctx, cwd, "rev-parse", "--verify", "--quiet", "HEAD") == "" {
		return reviewBase{"", "HEAD"}, nil
	}
	e := reviewError("resolveReviewMergeBase", cwd, "git", "Could not find a common commit between '"+b.name+"' and HEAD.")
	e.value["exitCode"] = o.code
	e.value["argumentCount"] = 4
	return reviewBase{}, e
}
func reviewHead(ctx context.Context, cwd string) string {
	return strings.TrimPrefix(gitRead(ctx, cwd, "symbolic-ref", "--quiet", "HEAD"), "refs/heads/")
}
func reviewCommits(ctx context.Context, root, explicit string) (object, error) {
	commits := []object{}
	empty := object{"commits": commits, "truncated": false}
	if root == "" {
		return empty, nil
	}
	head := gitRun(ctx, root, 5*time.Second, "rev-parse", "--verify", "--quiet", "HEAD")
	if head.code != 0 {
		if head.code == 1 && strings.TrimSpace(head.stderr) == "" {
			return empty, nil
		}
		return nil, reviewError("reviewCommit", root, "git cat-file", "Could not resolve the current branch commit.")
	}
	base, e := mergeReviewBase(ctx, root, reviewHead(ctx, root), explicit)
	if e != nil {
		return nil, e
	}
	o, e := reviewGit(ctx, root, "getReviewBranchCommits", gitOptions{limit: 128 << 10}, true, "log", "-z", "--no-notes", "--no-show-signature", "--format=%H%x00%s%x00%cI", "--max-count=101", base.ref+"..HEAD")
	if e != nil {
		return nil, e
	}
	fields := strings.Split(o.stdout, "\x00")
	for i := 0; i+3 < len(fields); i += 3 {
		if !reviewSHA.MatchString(fields[i]) || fields[i+2] == "" {
			return nil, reviewError("reviewCommit", root, "git cat-file", "Could not read branch commit metadata.")
		}
		commits = append(commits, object{"sha": fields[i], "subject": utf16Prefix(fields[i+1], 300), "committedAt": fields[i+2]})
	}
	if o.outputClipped && len(commits) == 0 {
		return nil, reviewError("reviewCommit", root, "git cat-file", "Branch commit metadata exceeds the response limit.")
	}
	return object{"commits": commits[:min(100, len(commits))], "truncated": len(commits) > 100 || o.outputClipped}, nil
}
func reviewCommit(ctx context.Context, cwd, sha string) (string, error) {
	opt := gitOptions{limit: 1 << 20, env: []string{"GIT_NO_LAZY_FETCH=1"}}
	present := func(ref string) bool {
		return gitExec(ctx, cwd, 5*time.Second, opt, "cat-file", "-e", ref+"^{commit}").code == 0
	}
	if !reviewSHA.MatchString(sha) || !present(sha) {
		return "", reviewError("reviewCommit", cwd, "git cat-file", "Selected commit is invalid or no longer available.")
	}
	obj, e := reviewGit(ctx, cwd, "reviewCommit.parents", gitOptions{limit: 1_000_000}, false, "cat-file", "commit", sha)
	if e != nil {
		return "", e
	}
	lines := strings.SplitN(obj.stdout, "\n", 3)
	if len(lines) > 1 {
		if parent, ok := strings.CutPrefix(lines[1], "parent "); ok {
			if !present(parent) {
				return "", reviewError("reviewCommit", cwd, "git cat-file", "Selected commit's parent is not available locally.")
			}
			return parent, nil
		}
	}
	return gitRead(ctx, cwd, "hash-object", "-t", "tree", "--stdin"), nil
}
