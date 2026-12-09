package server

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

var reviewIdent = regexp.MustCompile(`\$Id:[^$\n]*\$`)

func reviewFileCause(err error, method, path string) object {
	kind := "Unknown"
	if errors.Is(err, os.ErrNotExist) {
		kind = "NotFound"
	} else if errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.EISDIR) {
		kind = "BadResource"
	} else if errors.Is(err, os.ErrPermission) {
		kind = "PermissionDenied"
	}
	op := map[string]string{"realPath": "lstat", "stat": "stat", "readFile": "open", "writeFile": "open", "makeTempDirectoryScoped": "mkdtemp"}[method]
	if method == "readFile" && errors.Is(err, syscall.EISDIR) {
		return namedCause("PlatformError", kind+": FileSystem."+method+" ("+path+")", namedCause("Error", "EISDIR: illegal operation on a directory, read", nil))
	}
	inner := path
	var p *os.PathError
	if errors.As(err, &p) {
		inner = p.Path
	}
	return namedCause("PlatformError", kind+": FileSystem."+method+" ("+path+")", fileCause(err, op, inner))
}
func (s *Server) reviewWorkingFile(ctx context.Context, root string, r reviewInput) (string, error) {
	fail := func(stage, detail string, cause object) error {
		e := reviewError("getReviewDiffFileContents.workingTree."+stage, r.cwd, stage, detail)
		if cause != nil {
			e.value["cause"] = cause
		}
		return e
	}
	path := r.path
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	outside := "Diff file '" + r.path + "' resolves outside the review workspace."
	if !inDirectory(root, path) {
		return "", fail("path.resolve", outside, nil)
	}
	physical, e := filepath.EvalSymlinks(path)
	if e != nil {
		return "", fail("fs.realPath", "Could not resolve diff file '"+r.path+"'.", reviewFileCause(e, "realPath", path))
	}
	if !inDirectory(root, physical) {
		return "", fail("fs.realPath", outside, nil)
	}
	if s.internalFile(physical) {
		return "", fail("fs.realPath", "Diff file '"+r.path+"' is not available.", nil)
	}
	statErr := func(e error) error {
		return fail("fs.stat", "Could not inspect diff file '"+r.path+"'.", reviewFileCause(e, "stat", physical))
	}
	info, e := os.Stat(physical)
	if e != nil {
		return "", statErr(e)
	}
	if !info.Mode().IsRegular() {
		return "", fail("fs.stat", "Diff path '"+r.path+"' is not a file.", nil)
	}
	tooLarge := func() error { return fail("fs.stat", "Diff file '"+r.path+"' exceeds the 1 MB expansion limit.", nil) }
	if info.Size() > reviewFileLimit {
		return "", tooLarge()
	}
	rel, e := filepath.Rel(root, physical)
	if e != nil {
		return "", e
	}
	readErr := func(e error) error {
		return fail("fs.readFile", "Could not read diff file '"+r.path+"'.", reviewFileCause(e, "readFile", physical))
	}
	fd, e := os.OpenInRoot(root, rel)
	if e != nil {
		return "", readErr(e)
	}
	defer fd.Close()
	opened, e := fd.Stat()
	if e != nil {
		return "", statErr(e)
	}
	if !os.SameFile(info, opened) {
		return "", fail("fs.readFile", "Could not read diff file '"+r.path+"'.", nil)
	}
	data, e := io.ReadAll(io.LimitReader(fd, reviewFileLimit+1))
	if e != nil {
		return "", readErr(e)
	}
	if len(data) > reviewFileLimit {
		return "", tooLarge()
	}
	text := string(data)
	if strings.IndexByte(text, 0) >= 0 {
		return "", fail("fs.readFile", "Cannot expand binary file '"+r.path+"'.", nil)
	}
	text = reviewGitText(text, false)
	if !strings.Contains(text, "$Id:") {
		return text, nil
	}
	collapsed := reviewIdent.ReplaceAllStringFunc(text, func(string) string { return "$Id$" })
	if collapsed == text {
		return text, nil
	}
	attrs := strings.Split(gitRead(ctx, root, "check-attr", "-z", "ident", "filter", "--", r.path), "\x00")
	if len(attrs) < 6 || attrs[2] != "set" || attrs[5] != "unspecified" {
		return text, nil
	}
	if gitRun(ctx, root, 5*time.Second, "config", "--name-only", "--get-regexp", "^filter\\.unspecified\\.").code != 1 {
		return text, nil
	}
	hash := func(value string) gitOutput {
		return gitExec(ctx, root, 5*time.Second, gitOptions{limit: 1024, stdin: value}, "hash-object", "--stdin", "--path="+r.path)
	}
	a, b := hash("$Id: probe $"), hash("$Id$")
	if a.code == 0 && b.code == 0 && a.stdout == b.stdout {
		return collapsed, nil
	}
	return text, nil
}

func (s *Server) reviewContents(ctx context.Context, root string, r reviewInput) (object, error) {
	old, new := "", ""
	var e error
	fileFail := func(detail string) error { return reviewError("getReviewDiffFileContents", r.cwd, "git", detail) }
	at := func(rev, path string) (string, error) {
		o, e := reviewGit(ctx, r.cwd, "getReviewDiffFileContents.revision", gitOptions{limit: reviewFileLimit}, false, "show", "--end-of-options", rev+":"+path)
		if e == nil && strings.IndexByte(o.stdout, 0) >= 0 {
			e = fileFail("Cannot expand binary file '" + path + "'.")
		}
		return o.stdout, e
	}
	before := r.base
	switch r.kind {
	case "commit":
		if r.head == "" {
			return nil, fileFail("Selected commit is no longer available.")
		}
		parent, e := reviewCommit(ctx, r.cwd, r.head)
		if e != nil {
			return nil, e
		}
		if before != parent {
			return nil, fileFail("Selected commit changed. Refresh the comparison.")
		}
	case "working-tree":
		if before == "" {
			before = "HEAD"
		}
	case "branch-range":
		b, e := mergeReviewBase(ctx, r.cwd, "", r.base)
		if e != nil {
			return nil, e
		}
		before = b.ref
	}
	if r.change != "new" {
		old, e = at(before, r.previous)
		if e != nil {
			return nil, e
		}
	}
	if r.change != "deleted" {
		if r.kind == "commit" {
			new, e = at(strings.ToLower(r.head), r.path)
		} else {
			new, e = s.reviewWorkingFile(ctx, root, r)
		}
		if e != nil {
			return nil, e
		}
	}
	return object{"oldContents": old, "newContents": new}, nil
}
