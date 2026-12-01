package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"
)

type rpcFailure struct{ value object }

func (e *rpcFailure) Error() string   { return rawString(e.value, "message") }
func (e *rpcFailure) failure() object { return object{"_tag": "Fail", "error": e.value} }

func namedCause(name, message string, nested object) object {
	out := object{"name": name, "message": message}
	if nested != nil {
		out["cause"] = nested
	}
	return out
}
func fileCause(err error, op, path string) object {
	code, desc := "EIO", "i/o error"
	for _, v := range []struct {
		errno     error
		code, msg string
	}{
		{syscall.ENOENT, "ENOENT", "no such file or directory"}, {syscall.ENOTDIR, "ENOTDIR", "not a directory"},
		{syscall.EACCES, "EACCES", "permission denied"}, {syscall.EPERM, "EPERM", "operation not permitted"},
		{syscall.EISDIR, "EISDIR", "illegal operation on a directory"}, {syscall.ELOOP, "ELOOP", "too many symbolic links encountered"},
		{syscall.EEXIST, "EEXIST", "file already exists"}, {syscall.ENAMETOOLONG, "ENAMETOOLONG", "name too long"},
	} {
		if errors.Is(err, v.errno) {
			code, desc = v.code, v.msg
			break
		}
	}
	return namedCause("Error", fmt.Sprintf("%s: %s, %s '%s'", code, desc, op, path), nil)
}

func inputString(input object, key string, trim, nonempty bool, limit int) (string, error) {
	v, ok := input[key]
	if !ok {
		return "", fmt.Errorf("Missing key\n  at [%q]", key)
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("Expected string\n  at [%q]", key)
	}
	if trim {
		s = strings.Trim(s, jsWhitespace)
	}
	if nonempty && s == "" {
		name := "a value with a length of at least 1"
		if trim {
			name = "a non-blank string"
		}
		return "", fmt.Errorf("Expected %s\n  at [%q]", name, key)
	}
	if limit > 0 && jsLength(s) > limit {
		return "", fmt.Errorf("Expected a value with a length of at most %d\n  at [%q]", limit, key)
	}
	return s, nil
}
func absDir(path string) string {
	p, err := filepath.Abs(path)
	if err != nil {
		return filepath.Clean(path)
	}
	return p
}
func expandHome(path string) string {
	home, _ := os.UserHomeDir()
	if path == "~" {
		return home
	}
	if strings.HasPrefix(path, "~/") || strings.HasPrefix(path, `~\`) {
		return filepath.Join(home, path[2:])
	}
	return path
}

var winDrive = regexp.MustCompile(`^[a-zA-Z]:([\\/]|$)`)

func hostDrivePath(path string) string {
	if runtime.GOOS == "windows" && len(path) >= 2 && path[0] == '/' && ((path[1] >= 'a' && path[1] <= 'z') || (path[1] >= 'A' && path[1] <= 'Z')) && (len(path) == 2 || path[2] == '/') {
		return strings.ToUpper(path[1:2]) + ":/" + strings.TrimPrefix(path[2:], "/")
	}
	if runtime.GOOS == "linux" && winDrive.MatchString(path) && !strings.ContainsRune(path, 0) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, "wslpath", "-u", path).Output()
		if err == nil && len(out) > 0 && out[0] == '/' {
			return strings.TrimSuffix(string(out), "\n")
		}
	}
	return path
}
func networkPath(path string) bool {
	return len(path) >= 2 && strings.ContainsRune(`/\`, rune(path[0])) && strings.ContainsRune(`/\`, rune(path[1]))
}
func inDirectory(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && filepath.IsLocal(rel)
}
func realOrClean(path string) string {
	p, err := filepath.EvalSymlinks(path)
	if err == nil {
		return p
	}
	return filepath.Clean(path)
}
func equalExistingPath(a, b string) bool {
	if a == b {
		return true
	}
	x, err := os.Stat(a)
	if err != nil {
		return false
	}
	y, err := os.Stat(b)
	return err == nil && os.SameFile(x, y)
}
func (s *Server) internalFile(path string) bool {
	file, state, secrets := realOrClean(path), realOrClean(s.dir), realOrClean(filepath.Join(s.dir, "secrets"))
	if inDirectory(secrets, file) || inDirectory("/dev/fd", file) {
		return true
	}
	if equalExistingPath(filepath.Dir(file), state) && strings.Contains(strings.ToLower(filepath.Base(file)), ".sqlite") {
		return true
	}
	for p := file; filepath.Dir(p) != p; p = filepath.Dir(p) {
		if equalExistingPath(p, secrets) {
			return true
		}
	}
	return false
}

// Allow new descendants only when each existing ancestor resolves. A dangling link
// is an existing directory entry and must retain its own resolution error.
func resolveExistingAncestor(path string, allowMissing bool) (string, bool, error) {
	for p := path; ; p = filepath.Dir(p) {
		real, err := filepath.EvalSymlinks(p)
		if err == nil {
			suffix, _ := filepath.Rel(p, path)
			return filepath.Join(real, suffix), p == path, nil
		}
		if !allowMissing || !errors.Is(err, os.ErrNotExist) {
			return "", false, err
		}
		if _, statErr := os.Lstat(p); !errors.Is(statErr, os.ErrNotExist) || filepath.Dir(p) == p {
			return "", false, err
		}
	}
}

type fileRequest struct {
	cwd, path string
	write     bool
}

func (r fileRequest) fail(kind string, cause object, more object) error {
	action, name := "read", "ProjectReadFileError"
	if r.write {
		action, name = "write", "ProjectWriteFileError"
	}
	o := object{"_tag": name, "cwd": r.cwd, "relativePath": r.path, "failure": kind, "cause": cause,
		"message": fmt.Sprintf("Failed to %s workspace file '%s' in '%s'.", action, r.path, r.cwd)}
	for k, v := range more {
		o[k] = v
	}
	return &rpcFailure{o}
}
func (r fileRequest) outside() error {
	return r.fail("workspace_path_outside_root", namedCause("WorkspacePathOutsideRootError", "Workspace file path must be relative to the project root: "+r.path, nil), nil)
}
func (r fileRequest) escaped(root, path string) error {
	return r.fail("resolved_path_outside_root", namedCause("WorkspaceFilePathEscapeError", fmt.Sprintf("Workspace file '%s' resolves outside workspace root '%s': %s", r.path, r.cwd, path), nil), object{"resolvedWorkspaceRoot": root, "resolvedPath": path})
}
func (r fileRequest) opError(op, sysOp, resolved, path string, err error) error {
	msg := fmt.Sprintf("Workspace file operation '%s' failed at '%s' for resolved path '%s' (requested as '%s' in '%s').", op, path, resolved, r.path, r.cwd)
	return r.fail("operation_failed", namedCause("WorkspaceFileSystemOperationError", msg, fileCause(err, sysOp, path)), object{"resolvedPath": resolved, "operationPath": path, "operation": op})
}

type fileTarget struct {
	path, root, relative string
	exists               bool
}

func (r fileRequest) resolve(missing bool) (fileTarget, error) {
	cwd, requested := absDir(r.cwd), r.path
	if !r.write {
		host := hostDrivePath(requested)
		if strings.HasPrefix(requested, "~/") || strings.HasPrefix(requested, `~\`) {
			host = expandHome(requested)
		}
		if networkPath(host) {
			if !inDirectory(cwd, absDir(host)) {
				return fileTarget{}, r.outside()
			}
			host = absDir(host)
		}
		if filepath.IsAbs(host) {
			p, err := filepath.EvalSymlinks(host)
			if err != nil && !(missing && errors.Is(err, os.ErrNotExist)) {
				return fileTarget{}, r.opError("realpath-target", "realpath", host, host, err)
			}
			return fileTarget{path: p, relative: requested, exists: err == nil}, nil
		}
	}
	target := filepath.Join(cwd, requested)
	if filepath.IsAbs(requested) || cwd == target || !inDirectory(cwd, target) {
		return fileTarget{}, r.outside()
	}
	rel, _ := filepath.Rel(cwd, target)
	result := fileTarget{relative: filepath.ToSlash(rel)}
	root, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		if !r.write && missing && errors.Is(err, os.ErrNotExist) {
			return result, nil
		}
		return result, r.opError("realpath-workspace-root", "realpath", target, r.cwd, err)
	}
	candidate := target
	if r.write {
		candidate = filepath.Join(root, rel)
	}
	p, exists, err := resolveExistingAncestor(candidate, missing || r.write)
	if err != nil {
		return result, r.opError("realpath-target", "realpath", target, target, err)
	}
	if !inDirectory(root, p) {
		return result, r.escaped(root, p)
	}
	return fileTarget{path: p, root: root, relative: result.relative, exists: exists}, nil
}
