package server

import (
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/text/encoding/unicode"
)

var workflowFileReasons = map[string]string{
	"invalid-path":        "Workflow files must be absolute paths with the expected extension.",
	"root-unavailable":    "Workflow file root unavailable.",
	"not-found":           "Workflow file not found.",
	"outside-root":        "Path is outside the workflow files root.",
	"not-js":              "Resolved file has the wrong extension.",
	"not-regular-file":    "Workflow file is not a regular file.",
	"changed-during-read": "Workflow file changed between resolution and open.",
	"read-failed":         "Workflow file read failed.",
}

func workflowScriptError(path, reason string, cause object) error {
	return &rpcFailure{object{"_tag": "OrchestrationGetWorkflowScriptError", "scriptPath": path, "reason": reason,
		"cause": namedCause("OrchestrationWorkflowFileError", workflowFileReasons[reason], cause)}}
}

func workflowJS(path string) bool {
	// Node ignores trailing separators and treats a lone leading dot as part of the name.
	name := filepath.Base(path)
	return name != ".js" && strings.HasSuffix(name, ".js")
}

func readWorkflowScript(path string) (object, error) {
	if !filepath.IsAbs(path) || !workflowJS(path) {
		return nil, workflowScriptError(path, "invalid-path", nil)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, workflowScriptError(path, "root-unavailable", nil)
	}
	dir := filepath.Join(home, ".claude", "projects")
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, workflowScriptError(path, "root-unavailable", fileCause(err, "realpath", dir))
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, workflowScriptError(path, "not-found", fileCause(err, "realpath", path))
	}
	rel, err := filepath.Rel(realDir, resolved)
	if err != nil || !filepath.IsLocal(rel) {
		return nil, workflowScriptError(resolved, "outside-root", nil)
	}
	if !workflowJS(resolved) {
		return nil, workflowScriptError(resolved, "not-js", nil)
	}
	root, err := os.OpenRoot(realDir)
	if err != nil {
		return nil, workflowScriptError(resolved, "read-failed", fileCause(err, "open", resolved))
	}
	defer root.Close()
	f, err := root.OpenFile(rel, os.O_RDONLY|nonblockFlag|nofollowFlag, 0)
	if err != nil {
		return nil, workflowScriptError(resolved, "read-failed", fileCause(err, "open", resolved))
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil {
		return nil, workflowScriptError(resolved, "read-failed", fileCause(err, "fstat", resolved))
	}
	if !stat.Mode().IsRegular() {
		return nil, workflowScriptError(resolved, "not-regular-file", nil)
	}
	current, err := root.Lstat(rel)
	if err != nil {
		return nil, workflowScriptError(resolved, "read-failed", fileCause(err, "lstat", resolved))
	}
	if !os.SameFile(stat, current) {
		return nil, workflowScriptError(resolved, "changed-during-read", nil)
	}
	const limit = 256 * 1024
	data, err := io.ReadAll(io.LimitReader(f, min(stat.Size(), limit)))
	if err != nil {
		return nil, workflowScriptError(resolved, "read-failed", fileCause(err, "read", resolved))
	}
	text, err := unicode.UTF8.NewDecoder().Bytes(data)
	if err != nil {
		return nil, err
	}
	return object{"scriptPath": resolved, "contents": string(text), "truncated": stat.Size() > limit}, nil
}
