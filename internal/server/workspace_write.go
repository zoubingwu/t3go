package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func workspaceRoot(path string) string {
	if path == "" {
		return ""
	}
	path = absDir(path)
	real, e := filepath.EvalSymlinks(path)
	if e == nil {
		path = real
	} else if !errors.Is(e, os.ErrNotExist) {
		return ""
	}
	if filepath.Dir(path) == path {
		return ""
	}
	return path
}

func registeredWorktree(project, real string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "worktree", "list", "--porcelain", "-z")
	cmd.Dir = project
	output, e := cmd.Output()
	if e != nil {
		return false
	}
	for _, record := range strings.Split(string(output), "\x00\x00") {
		fields := strings.Split(record, "\x00")
		if len(fields) == 0 {
			continue
		}
		path, ok := strings.CutPrefix(fields[0], "worktree ")
		if ok && workspaceRoot(path) == real {
			return true
		}
	}
	return false
}
func (s *Server) knownWorkspace(real string) bool {
	within := func(p string) bool { p = workspaceRoot(p); return p != "" && inDirectory(p, real) }
	managed := []string{filepath.Join(s.Base, "worktrees")}
	if settings, e := s.settings(); e == nil {
		configured := []string{rawString(settings, "worktreesDirectory")}
		prev, _ := settings["previousWorktreesDirectories"].([]any)
		for _, v := range prev {
			if p, ok := v.(string); ok {
				configured = append(configured, p)
			}
		}
		for _, p := range configured {
			p = expandHome(p)
			if filepath.IsAbs(p) && filepath.Dir(filepath.Clean(p)) != filepath.Clean(p) {
				managed = append(managed, filepath.Clean(p))
			}
		}
	}
	for _, p := range managed {
		if within(p) {
			return true
		}
	}
	projects, _ := s.projects(true)
	byID := map[string]string{}
	for _, proj := range projects {
		root := rawString(proj, "workspaceRoot")
		if within(root) {
			return true
		}
		byID[rawString(proj, "id")] = root
		folders, _ := proj["trackedFolders"].([]any)
		for _, v := range folders {
			folder, _ := v.(object)
			if folder["discovered"] != true && within(rawString(folder, "path")) {
				return true
			}
		}
	}
	rows, e := s.exportReaders.Query(`SELECT DISTINCT project_id,json_extract(payload_json,'$.worktreePath') FROM orchestration_v2_projection_threads WHERE deleted_at IS NULL AND json_extract(payload_json,'$.worktreePath') IS NOT NULL`)
	if e != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var project, p string
		if rows.Scan(&project, &p) != nil || !filepath.IsAbs(p) || !within(p) {
			continue
		}
		for _, base := range managed {
			if inDirectory(base, p) {
				return true
			}
		}
		if root := byID[project]; root != "" && registeredWorktree(root, workspaceRoot(p)) {
			return true
		}
	}
	return false
}
func gitMetadataPath(path string) (bool, error) {
	for _, part := range strings.Split(filepath.ToSlash(path), "/") {
		name, _, _ := strings.Cut(part, ":")
		switch strings.ToUpper(strings.TrimRight(name, ". ")) {
		case ".GIT", "GIT~1":
			return true, nil
		}
	}
	for p := filepath.Dir(path); ; p = filepath.Dir(p) {
		entries := map[string]os.FileInfo{}
		for _, key := range []string{"HEAD", "commondir", "objects", "refs", ".git"} {
			i, e := os.Lstat(filepath.Join(p, key))
			if e != nil && !errors.Is(e, os.ErrNotExist) && !errors.Is(e, syscall.ENOTDIR) {
				return false, e
			}
			entries[key] = i
		}
		if entries["HEAD"] != nil && (entries["commondir"] != nil || (entries["objects"] != nil && entries["refs"] != nil)) {
			return true, nil
		}
		if (entries[".git"] != nil && entries[".git"].Mode().IsRegular()) || filepath.Dir(p) == p {
			return false, nil
		}
	}
}
func (s *Server) writeFile(p object) (object, error) {
	r, e := fileInput(p, true)
	if e != nil {
		return nil, e
	}
	contents, e := inputString(p, "contents", false, false, 0)
	if e != nil {
		return nil, e
	}
	root, e := filepath.EvalSymlinks(absDir(r.cwd))
	if e != nil || !s.knownWorkspace(root) {
		var nested object
		if e != nil {
			real, _, _ := resolveExistingAncestor(absDir(r.cwd), true)
			if real == "" {
				real = absDir(r.cwd)
			}
			kind := "Unknown"
			if errors.Is(e, os.ErrNotExist) {
				kind = "NotFound"
			}
			nested = namedCause("PlatformError", kind+": FileSystem.realPath ("+absDir(r.cwd)+")", fileCause(e, "lstat", real))
		}
		return nil, r.fail("workspace_path_outside_root", namedCause("UnknownWorkspaceError", "'"+r.cwd+"' is not a registered project, a tracked folder, a managed worktree, or a thread's worktree.", nested), nil)
	}
	t, e := r.resolve(false)
	if e != nil {
		return nil, e
	}
	for _, path := range []string{t.path, filepath.Join(t.root, t.relative)} {
		blocked, e := gitMetadataPath(path)
		if e != nil {
			return nil, r.opError("stat", "lstat", t.path, path, e)
		}
		if blocked {
			return nil, r.escaped(t.root, t.path)
		}
	}
	if s.internalFile(t.path) {
		return nil, r.outside()
	}
	dir, e := os.OpenRoot(t.root)
	if e != nil {
		return nil, r.opError("realpath-workspace-root", "realpath", t.path, r.cwd, e)
	}
	defer dir.Close()
	rel, _ := filepath.Rel(t.root, t.path)
	if t.exists && !strings.HasPrefix(contents, utf8BOM) {
		if f, e := dir.OpenFile(rel, os.O_RDONLY|nofollowFlag|nonblockFlag, 0); e == nil {
			var b [3]byte
			_, e = io.ReadFull(f, b[:])
			f.Close()
			if e == nil && bytes.Equal(b[:], []byte(utf8BOM)) {
				contents = utf8BOM + contents
			}
		}
	}
	if e = dir.MkdirAll(filepath.Dir(rel), 0777); e != nil {
		return nil, r.opError("make-directory", "mkdir", t.path, filepath.Dir(t.path), e)
	}
	f, e := dir.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|nofollowFlag, 0666)
	if e == nil {
		_, e = f.WriteString(contents)
		ce := f.Close()
		if e == nil {
			e = ce
		}
	}
	if e != nil {
		return nil, r.opError("write-file", "open", t.path, t.path, e)
	}
	return object{"relativePath": t.relative}, nil
}
