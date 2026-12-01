package server

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

func invalidProject(cmd, detail string) error {
	return mutationFailure(cmd, namedCause("ProjectInvalidError", detail, nil))
}

func normalizeProjectFolders(cmd, root string, folders, known []any) ([]any, error) {
	normalized := []any{}
	seen := map[string]bool{}
	for _, v := range folders {
		f := asObject(v)
		if f["discovered"] == true {
			continue
		}
		p := rawString(f, "path")
		if !filepath.IsAbs(p) {
			return nil, invalidProject(cmd, fmt.Sprintf("Tracked folder '%s' must be an absolute path.", p))
		}
		p = filepath.Clean(p)
		if p == root {
			return nil, invalidProject(cmd, "The project's own folder is always part of it; track other folders.")
		}
		if inDirectory(p, root) {
			return nil, invalidProject(cmd, fmt.Sprintf("Tracked folder '%s' contains the project's own folder.", p))
		}
		if seen[p] {
			return nil, invalidProject(cmd, fmt.Sprintf("Tracked folder '%s' is listed twice.", p))
		}
		seen[p] = true
		normalized = append(normalized, object{"path": p, "name": f["name"]})
	}
	if len(normalized) > trackedFolderLimit {
		return nil, invalidProject(cmd, fmt.Sprintf("A project tracks at most %d added folders; %d were given.", trackedFolderLimit, len(normalized)))
	}
	existing := map[string]bool{}
	for _, v := range known {
		existing[rawString(asObject(v), "path")] = true
	}
	for _, v := range normalized {
		p := rawString(asObject(v), "path")
		if !existing[p] && !folderDirectory(p) {
			return nil, invalidProject(cmd, fmt.Sprintf("'%s' is not a folder on this machine.", p))
		}
	}
	return projectFolders(root, normalized), nil
}

func updateProjectFolders(m, current object, root string) error {
	previous := rawString(current, "workspaceRoot")
	if root == "" || root == previous {
		delete(m, "workspaceRoot")
		root = previous
	}
	list, replace := m["trackedFolders"].([]any)
	track, untrack := arrayField(m, "trackFolders"), arrayField(m, "untrackFolders")
	if !replace && len(track)+len(untrack) == 0 && root == previous {
		return nil
	}
	known := arrayField(current, "trackedFolders")
	if !replace {
		list = known
	}
	removed := map[string]bool{}
	for _, v := range untrack {
		removed[absDir(v.(string))] = true
	}
	kept := []any{}
	paths := map[string]bool{}
	for _, v := range list {
		f := asObject(v)
		p := absDir(rawString(f, "path"))
		if f["discovered"] != true && !removed[p] {
			kept = append(kept, f)
			paths[p] = true
		}
	}
	for _, v := range track {
		if !paths[absDir(rawString(asObject(v), "path"))] {
			kept = append(kept, v)
		}
	}
	folders, err := normalizeProjectFolders(rawString(m, "commandId"), root, kept, known)
	if err != nil {
		return err
	}
	m["trackedFolders"] = folders
	return nil
}

func worktreeContainer(root string) bool {
	data, err := os.ReadFile(filepath.Join(root, ".git"))
	if err != nil {
		return false
	}
	line, _, _ := strings.Cut(string(data), "\n")
	target, ok := strings.CutPrefix(line, "gitdir:")
	if !ok || strings.TrimSpace(target) == "" {
		return false
	}
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		return false
	}
	gitDir, err := filepath.EvalSymlinks(resolveFrom(root, strings.TrimSpace(target)))
	if err != nil || real == gitDir || !inDirectory(real, gitDir) {
		return false
	}
	git := func(args ...string) string { return gitRead(context.Background(), root, args...) }
	switch git("rev-parse", "--is-bare-repository") {
	case "true":
	case "false":
		if git("rev-parse", "--quiet", "--verify", "HEAD^{commit}") == "" {
			return false
		}
		if _, err := os.Stat(filepath.Join(gitDir, "index")); !os.IsNotExist(err) {
			return false
		}
	default:
		return false
	}
	out := git("worktree", "list", "--porcelain", "-z")
	if out == "" {
		out = strings.ReplaceAll(git("worktree", "list", "--porcelain"), "\n", "\x00")
	}
	first := true
	for field := range strings.SplitSeq(out, "\x00") {
		p, ok := strings.CutPrefix(field, "worktree ")
		if !ok {
			continue
		}
		if first {
			first = false
			continue
		}
		linked, err := filepath.EvalSymlinks(p)
		if err == nil && linked != real && inDirectory(real, linked) {
			return true
		}
	}
	return false
}

func rejectWSLProject(cmd, root string) error {
	if runtime.GOOS == "windows" {
		path := strings.ToLower(strings.ReplaceAll(root, `\`, "/"))
		for _, prefix := range []string{"//?/unc/", "//./unc/"} {
			if strings.HasPrefix(path, prefix) {
				path = "//" + strings.TrimPrefix(path, prefix)
				break
			}
		}
		if strings.HasPrefix(path, "//wsl$/") || strings.HasPrefix(path, "//wsl.localhost/") {
			return invalidProject(cmd, root+" is inside WSL. Add it to the WSL backend instead of the Windows one.")
		}
	}
	return nil
}

func sameFolders(a, b []any) bool {
	return slices.EqualFunc(a, b, func(x, y any) bool {
		left, right := asObject(x), asObject(y)
		return left["path"] == right["path"] && left["name"] == right["name"] && (left["discovered"] == true) == (right["discovered"] == true)
	})
}

func (s *Server) scheduleFolderSync(p object) {
	if s.ctx == nil || p["deletedAt"] != nil {
		return
	}
	id, root := rawString(p, "id"), rawString(p, "workspaceRoot")
	at := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || at.Before(s.folderSyncDue[id]) {
		return
	}
	if s.folderSyncDue == nil {
		s.folderSyncDue = map[string]time.Time{}
	}
	s.folderSyncDue[id] = at.Add(30 * time.Second)
	stored := arrayField(p, "trackedFolders")
	s.jobs.Go(func() {
		found := discoveredFolders(root)
		if sameFolders(mergeProjectFolders(found, stored), stored) {
			return
		}
		s.projectMu.Lock()
		defer s.projectMu.Unlock()
		if s.ctx.Err() != nil {
			return
		}
		row, err := projectFrom(s.db, id)
		if err != nil || row["deletedAt"] != nil || row["workspaceRoot"] != root {
			return
		}
		current := arrayField(row, "trackedFolders")
		folders := mergeProjectFolders(found, current)
		if sameFolders(folders, current) {
			return
		}
		tx, err := s.db.Begin()
		if err != nil {
			return
		}
		defer tx.Rollback()
		ts := now()
		_, err = tx.Exec("UPDATE projection_projects SET tracked_folders_json=?,updated_at=? WHERE project_id=?", jsonValue(folders), ts, id)
		if err != nil {
			return
		}
		cmd := fmt.Sprintf("project-folders:%s:%d", id, at.UnixMilli())
		payload := object{"projectId": id, "trackedFolders": folders, "updatedAt": ts}
		if recordProjectEvent(tx, id, cmd, "project.meta.update", "project.meta-updated", ts, payload) == nil && tx.Commit() == nil {
			s.notify("shell")
		}
	})
}
