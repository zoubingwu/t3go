package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode/utf16"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"
)

func sortedEntries(entries []object, key string) {
	order := collate.New(language.AmericanEnglish)
	slices.SortStableFunc(entries, func(a, b object) int { return order.CompareString(rawString(a, key), rawString(b, key)) })
}
func optionalString(p object, key string, nonempty bool, limit int) (string, error) {
	if p[key] == nil {
		return "", nil
	}
	if _, ok := p[key].(string); !ok {
		return "", fmt.Errorf("Expected string | null\n  at [%q]", key)
	}
	return inputString(p, key, true, nonempty, limit)
}

func (s *Server) browse(p object) (object, error) {
	part, e := inputString(p, "partialPath", true, true, 512)
	if e != nil {
		return nil, e
	}
	cwd, e := optionalString(p, "cwd", true, 512)
	if e != nil {
		return nil, e
	}
	from := ""
	if cwd != "" {
		from = " from '" + cwd + "'"
	}
	fail := func(failure string, why object, fields object) error {
		value := object{"_tag": "FilesystemBrowseError", "partialPath": part, "failure": failure, "message": "Failed to browse filesystem path '" + part + "'" + from + ".", "cause": why}
		if cwd != "" {
			value["cwd"] = cwd
		}
		for k, v := range fields {
			value[k] = v
		}
		return &rpcFailure{value}
	}
	if runtime.GOOS != "windows" && (winDrive.MatchString(part) || strings.HasPrefix(part, `\\`)) {
		return nil, fail("windows_path_unsupported", namedCause("WorkspaceEntriesWindowsPathUnsupportedError", "Windows-style workspace path '"+part+"' is not supported on '"+runtime.GOOS+"'"+from+".", nil), object{"platform": runtime.GOOS})
	}
	resolved := absDir(expandHome(part))
	if part == "." || part == ".." || strings.HasPrefix(part, "./") || strings.HasPrefix(part, "../") || strings.HasPrefix(part, `.\`) || strings.HasPrefix(part, `..\`) {
		if cwd == "" {
			return nil, fail("current_project_required", namedCause("WorkspaceEntriesCurrentProjectRequiredError", "A current project is required to browse relative workspace path '"+part+"'.", nil), nil)
		}
		resolved = absDir(filepath.Join(expandHome(cwd), part))
	}
	parent, prefix := filepath.Dir(resolved), filepath.Base(resolved)
	if part == "~" || strings.HasSuffix(part, "/") || strings.HasSuffix(part, `\`) {
		parent, prefix = resolved, ""
	}
	dirs, e := os.ReadDir(parent)
	if e != nil && !errors.Is(e, os.ErrPermission) {
		fields := object{"parentPath": parent}
		if errors.Is(e, os.ErrNotExist) {
			fields["pathMissing"] = true
		}
		return nil, fail("read_directory_failed", namedCause("WorkspaceEntriesReadDirectoryError", "Failed to read workspace directory '"+parent+"' while browsing '"+part+"'"+from+".", fileCause(e, "scandir", parent)), fields)
	}
	entries := []object{}
	links := []object{}
	for _, d := range dirs {
		n := d.Name()
		if !strings.HasPrefix(strings.ToLower(n), strings.ToLower(prefix)) || (strings.HasPrefix(n, ".") && prefix != "" && !strings.HasPrefix(prefix, ".")) {
			continue
		}
		v := object{"name": n, "fullPath": filepath.Join(parent, n)}
		if d.IsDir() {
			entries = append(entries, v)
		} else if d.Type()&os.ModeSymlink != 0 {
			links = append(links, v)
		}
	}
	// Release each slot only when its stat actually returns, including after a timeout.
	for i := 0; i < len(links); i += 2 {
		done := make(chan object, 2)
		pending := 0
		for _, v := range links[i:min(i+2, len(links))] {
			select {
			case s.browseStats <- struct{}{}:
				pending++
				go func() {
					defer func() { <-s.browseStats }()
					info, e := os.Stat(rawString(v, "fullPath"))
					if e == nil && info.IsDir() {
						done <- v
					} else {
						done <- nil
					}
				}()
			default:
			}
		}
		timer := time.NewTimer(time.Second)
		for pending > 0 {
			select {
			case v := <-done:
				pending--
				if v != nil {
					entries = append(entries, v)
				}
			case <-timer.C:
				pending = 0
			}
		}
		timer.Stop()
	}
	sortedEntries(entries, "name")
	return object{"parentPath": parent, "entries": entries}, nil
}

type cappedOutput struct {
	total     int
	b         bytes.Buffer
	limit     int
	truncated bool
}

func (c *cappedOutput) Write(data []byte) (int, error) {
	c.total += len(data)
	keep := min(len(data), c.limit-c.b.Len())
	c.b.Write(data[:keep])
	c.truncated = c.truncated || keep < len(data)
	return len(data), nil
}
func workspaceGit(cwd, stdin string, limit int, args ...string) (string, int, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.fsmonitor=false"}, args...)...)
	cmd.Dir = cwd
	cmd.Stdin = strings.NewReader(stdin)
	out := cappedOutput{limit: limit}
	cmd.Stdout = &out
	e := cmd.Run()
	exit := 0
	if e != nil {
		exit = -1
		var code *exec.ExitError
		if errors.As(e, &code) {
			exit = code.ExitCode()
		}
	}
	return out.b.String(), exit, out.truncated
}

type entriesInput struct {
	cwd, root, method string
	query             string
	limit             int
}

func (r entriesInput) fail(code string, cause object, detail string) error {
	tag, msg := "ProjectListEntriesError", "Failed to list workspace entries in '"+r.cwd+"'."
	if r.method == "projects.searchEntries" {
		tag, msg = "ProjectSearchEntriesError", "Failed to search workspace entries in '"+r.cwd+"'."
	}
	if r.method == "projects.searchContents" {
		tag, msg = "ProjectSearchContentsError", "Failed to search workspace contents in '"+r.cwd+"'."
	}
	o := object{"_tag": tag, "cwd": r.cwd, "failure": code, "normalizedCwd": r.root, "cause": cause, "message": msg}
	if detail != "" {
		o["detail"] = detail
	}
	if r.limit != 0 {
		o["queryLength"] = jsLength(r.query)
		o["limit"] = r.limit
	}
	return &rpcFailure{o}
}
func (r entriesInput) checkRoot() error {
	info, e := os.Stat(r.root)
	if errors.Is(e, os.ErrNotExist) {
		return r.fail("workspace_root_not_found", namedCause("WorkspaceRootNotExistsError", "Workspace root does not exist: "+r.root, nil), "")
	}
	if e != nil {
		return r.fail("workspace_root_stat_failed", namedCause("WorkspaceRootStatFailedError", "Failed to stat workspace root '"+r.root+"' during 'validate-existing'.", fileCause(e, "stat", r.root)), "validate-existing")
	}
	if !info.IsDir() {
		return r.fail("workspace_root_not_directory", namedCause("WorkspaceRootNotDirectoryError", "Workspace root is not a directory: "+r.root, nil), "")
	}
	return nil
}

func listIgnored(r entriesInput) (object, error) {
	output, status, _ := workspaceGit(r.root, "", 4<<20, "ls-files", "--others", "--ignored", "--exclude-standard", "--directory", "--no-empty-directory", "-z")
	paths := []string{}
	if status == 0 {
		for _, p := range strings.Split(output, "\x00") {
			if p != "" && !strings.HasSuffix(p, "/") && strings.Contains(strings.ToLower(p), strings.ToLower(r.query)) {
				paths = append(paths, p)
			}
		}
	}
	slices.SortFunc(paths, func(a, b string) int { return slices.Compare(utf16.Encode([]rune(a)), utf16.Encode([]rune(b))) })
	files := []object{}
	for _, p := range paths[:min(len(paths), 200)] {
		info, e := os.Lstat(filepath.Join(r.root, p))
		if e == nil && info.Mode().IsRegular() {
			files = append(files, object{"path": p, "byteLength": info.Size()})
		}
	}
	return object{"files": files, "truncated": len(paths) > 200}, nil
}

func (r entriesInput) directoryError(part, parent string, cause object) error {
	msg := "Failed to read workspace directory '" + parent + "' while browsing '" + part + "' from '" + r.root + "'."
	return r.fail("directory_list_failed", namedCause("WorkspaceEntriesReadDirectoryError", msg, cause), msg)
}
func pathHasGit(p string) bool {
	return slices.Contains(strings.Split(filepath.ToSlash(p), "/"), ".git")
}
func linkEntryKind(full, root string, ancestors []string) string {
	real, e := filepath.EvalSymlinks(full)
	if e != nil || !inDirectory(root, real) {
		return ""
	}
	rel, _ := filepath.Rel(root, real)
	if pathHasGit(rel) {
		return ""
	}
	i, e := os.Stat(real)
	if e != nil {
		return ""
	}
	if i.Mode().IsRegular() {
		return "file"
	}
	if !i.IsDir() {
		return ""
	}
	for _, ancestor := range ancestors {
		if inDirectory(real, ancestor) {
			return ""
		}
	}
	return "directory"
}
func classifyIgnores(root, rel string, entries []object) {
	if len(entries) == 0 {
		return
	}
	base, prefix := root, ""
	check := func(paths []string) (string, int) {
		stdin := ""
		if len(paths) > 0 {
			var b strings.Builder
			for _, p := range paths {
				b.WriteString("./")
				b.WriteString(strings.TrimPrefix(p, prefix))
				b.WriteByte(0)
			}
			stdin = b.String()
		}
		out, status, _ := workspaceGit(base, stdin, 16<<20, "check-ignore", "-z", "--stdin")
		return out, status
	}
	path := ""
	for _, s := range strings.Split(rel, "/") {
		if s == "" {
			continue
		}
		path = filepath.ToSlash(filepath.Join(path, s))
		if _, e := os.Lstat(filepath.Join(root, path, ".git")); e == nil {
			if _, status := check([]string{path + "/.git"}); status == 128 {
				base = filepath.Join(root, path)
				prefix = path + "/"
			}
		}
	}
	for offset := 0; offset < len(entries); offset += 1000 {
		chunk := entries[offset:min(offset+1000, len(entries))]
		paths := make([]string, len(chunk))
		for i, e := range chunk {
			paths[i] = rawString(e, "path")
		}
		out, status := check(paths)
		if status != 0 && status != 1 {
			break
		}
		ignored := map[string]bool{}
		for _, v := range strings.Split(out, "\x00") {
			ignored[prefix+strings.TrimPrefix(v, "./")] = true
		}
		for _, e := range chunk {
			if ignored[rawString(e, "path")] {
				e["ignored"] = true
			}
		}
	}
}
func (r entriesInput) listChildren(part string) (object, error) {
	parent := filepath.Join(r.root, part)
	if filepath.IsAbs(part) {
		parent = part
	}
	rel, _ := filepath.Rel(r.root, parent)
	if part != "" && (filepath.IsAbs(part) || rel == "." || !inDirectory(r.root, parent)) {
		return nil, r.directoryError(part, parent, namedCause("WorkspacePathOutsideRootError", "Workspace file path must be relative to the project root: "+part, nil))
	}
	if rel == "." {
		rel = ""
	}
	rel = filepath.ToSlash(rel)
	realRoot, e := filepath.EvalSymlinks(r.root)
	if e != nil {
		return nil, r.directoryError(part, parent, fileCause(e, "realpath", r.root))
	}
	dir, e := filepath.EvalSymlinks(parent)
	if e != nil {
		return nil, r.directoryError(part, parent, fileCause(e, "realpath", parent))
	}
	realRel, _ := filepath.Rel(realRoot, dir)
	if !inDirectory(realRoot, dir) || pathHasGit(rel) || pathHasGit(realRel) {
		return nil, r.directoryError(part, parent, namedCause("Error", "Directory must be inside the workspace and outside .git.", nil))
	}
	children, e := os.ReadDir(dir)
	if e != nil {
		return nil, r.directoryError(part, parent, fileCause(e, "scandir", dir))
	}
	visited := []string{realRoot}
	anc := r.root
	for _, v := range strings.Split(rel, "/") {
		if v != "" {
			anc = filepath.Join(anc, v)
			visited = append(visited, realOrClean(anc))
		}
	}
	entries := []object{}
	for _, d := range children {
		if d.Name() == ".git" {
			continue
		}
		kind := ""
		switch {
		case d.IsDir():
			kind = "directory"
		case d.Type().IsRegular():
			kind = "file"
		case d.Type()&os.ModeSymlink != 0:
			kind = linkEntryKind(filepath.Join(dir, d.Name()), realRoot, visited)
		}
		if kind != "" {
			entries = append(entries, object{"path": filepath.ToSlash(filepath.Join(rel, d.Name())), "kind": kind})
		}
	}
	classifyIgnores(r.root, rel, entries)
	return object{"entries": entries, "truncated": false}, nil
}

func (s *Server) projectEntries(method string, p object) (object, error) {
	cwd, e := inputString(p, "cwd", true, true, 0)
	if e != nil {
		return nil, e
	}
	r := entriesInput{cwd: cwd, root: absDir(expandHome(cwd)), method: method}
	var part string
	switch method {
	case "projects.listIgnoredFiles":
		if _, ok := p["query"]; ok {
			r.query, e = inputString(p, "query", true, false, 256)
		}
	case "projects.listEntries":
		part, e = optionalString(p, "directoryPath", false, 0)
	case "projects.searchContents", "projects.searchEntries":
		name := method == "projects.searchEntries"
		maxLimit := 500
		if name {
			maxLimit = 200
		}
		r.query, e = inputString(p, "query", name, !name, 256)
		if e != nil {
			return nil, e
		}
		v, ok := p["limit"]
		if !ok {
			return nil, fmt.Errorf("Missing key\n  at [\"limit\"]")
		}
		n, ok := v.(float64)
		switch {
		case !ok:
			return nil, fmt.Errorf("Expected number\n  at [\"limit\"]")
		case n != float64(int(n)):
			return nil, fmt.Errorf("Expected an integer\n  at [\"limit\"]")
		case n <= 0:
			return nil, fmt.Errorf("Expected a value greater than or equal to 1\n  at [\"limit\"]")
		case n > float64(maxLimit):
			return nil, fmt.Errorf("Expected a value less than or equal to %d\n  at [\"limit\"]", maxLimit)
		}
		r.limit = int(n)
		if name {
			if k := p["kind"]; k != nil && k != "file" && k != "directory" {
				return nil, fmt.Errorf("Expected \"file\" | \"directory\" | null\n  at [\"kind\"]")
			}
			if v := p["imageOnly"]; v != nil {
				if _, ok := v.(bool); !ok {
					return nil, fmt.Errorf("Expected boolean | null\n  at [\"imageOnly\"]")
				}
			}
			break
		}
		for _, key := range []string{"caseSensitive", "wholeWord", "useRegex"} {
			v, ok := p[key]
			if !ok {
				return nil, fmt.Errorf("Missing key\n  at [%q]", key)
			}
			if _, ok := v.(bool); !ok {
				return nil, fmt.Errorf("Expected boolean\n  at [%q]", key)
			}
		}
	}
	if e != nil {
		return nil, e
	}
	if e = r.checkRoot(); e != nil {
		return nil, e
	}
	switch method {
	case "projects.listIgnoredFiles":
		return listIgnored(r)
	case "projects.searchEntries":
		return r.nameSearch(p)
	case "projects.searchContents":
		return r.contentMatches(s, p)
	}
	if p["directoryPath"] != nil {
		return r.listChildren(part)
	}
	return r.listIndex()
}
