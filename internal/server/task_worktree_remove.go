package server

import (
	"context"
	"errors"
	"fmt"
	"hash/maphash"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

func (s *Server) removeTaskWorktree(ctx context.Context, r gitInput, allow bool) (bool, error) {
	t, err := s.findTask(r.path)
	if err != nil {
		return true, taskActionError(r.cwd, "remove", err)
	}
	path := absDir(r.path)
	if t == nil || path != t.Root && path != t.ProjectPath {
		return false, nil
	}
	slot := &s.taskLeases[maphash.String(gitSlotSeed, t.Root)%uint64(len(s.taskLeases))]
	slot.Lock()
	defer slot.Unlock()
	t, err = s.findTask(path)
	if err == nil && t != nil && (t.Root == path || t.ProjectPath == path) {
		err = s.clearTaskFolder(ctx, t, r.force, allow, true, "", nil)
	}
	if err != nil {
		return true, taskActionError(r.cwd, "remove", err)
	}
	return true, nil
}
func holdsOnlyLinks(path string) bool {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	if err != nil {
		return false
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return true
	}
	if !info.IsDir() || folderExists(filepath.Join(path, ".git")) {
		return false
	}
	names, err := os.ReadDir(path)
	if err != nil {
		return false
	}
	for _, n := range names {
		if !holdsOnlyLinks(filepath.Join(path, n.Name())) {
			return false
		}
	}
	return true
}
func clearTaskLinks(path string, force, keepLinks bool) bool {
	if (!keepLinks || holdsOnlyLinks(path)) && removeWorktreeLinks(path) {
		return true
	}
	return force && os.RemoveAll(path) == nil
}
func (s *Server) clearTaskFolder(ctx context.Context, t *taskCheckout, force, allow, laidOut bool, branch string, createdBranches map[string]bool) error {
	if err := s.checkTaskLocation(t); err != nil {
		return err
	}
	if laidOut {
		if text, err := s.layoutText(*t, "remove", allow); err == nil && text != "" {
			var paths []string
			for _, r := range t.Repositories {
				paths = append(paths, r.Path)
			}
			_ = s.runTaskLayout(ctx, *t, "remove", text, branch, "", paths, allow, nil, nil)
		}
	}
	type keptPath struct{ path, reason string }
	var kept []keptPath
	remove := func(src, path string) bool {
		if !safeTaskDestination(t.Root, path) || path != t.mapped(src) {
			kept = append(kept, keptPath{path, "is not at its recorded location"})
			return false
		}
		for _, k := range kept {
			if inDirectory(path, k.path) {
				kept = append(kept, keptPath{path, "holds a repository that was kept"})
				return false
			}
		}
		if !folderExists(path) {
			gitRun(ctx, src, 10*time.Second, "worktree", "prune")
			return true
		}
		if err := removeGitWorktree(ctx, src, path, force); err != nil {
			kept = append(kept, keptPath{path, taskErrorDetail(err)})
			return false
		}
		if createdBranches[src] {
			gitRun(ctx, src, 10*time.Second, "branch", "-D", "--", branch)
		}
		return true
	}
	repos := slices.Clone(t.Repositories)
	slices.SortStableFunc(repos, func(a, b taskRepository) int {
		return strings.Count(filepath.ToSlash(b.Checkout), "/") - strings.Count(filepath.ToSlash(a.Checkout), "/")
	})
	for _, r := range repos {
		if remove(r.Path, r.Checkout) {
			t.Repositories = slices.DeleteFunc(t.Repositories, func(item taskRepository) bool { return item.Checkout == r.Checkout })
			if err := s.putTask(*t); err != nil {
				return err
			}
		}
	}
	if t.ProjectIsWorktree {
		remove(t.ProjectRoot, t.ProjectPath)
	} else if !slices.ContainsFunc(kept, func(k keptPath) bool { return inDirectory(t.ProjectPath, k.path) }) && !clearTaskLinks(t.ProjectPath, force, true) {
		kept = append(kept, keptPath{t.ProjectPath, "has files that exist only in this folder"})
	}
	if len(kept) == 0 {
		if clearTaskLinks(t.Root, force, false) {
			_, err := s.db.Exec("DELETE FROM task_folders WHERE root=?", t.Root)
			return err
		}
		kept = append(kept, keptPath{t.Root, "has files that exist only in this folder"})
	}
	notes := make([]string, len(kept))
	for i, k := range kept {
		notes[i] = fmt.Sprintf("%s (%s)", k.path, k.reason)
	}
	return errors.New("Kept " + strings.Join(notes, ", ") + ".")
}

func (s *Server) checkTaskLocation(t *taskCheckout) error {
	if !filepath.IsAbs(t.Root) || t.Root == filepath.Dir(t.Root) || t.Root != filepath.Clean(t.Root) || t.ProjectPath != t.mapped(t.ProjectRoot) || !safeTaskDestination(t.Root, t.ProjectPath) || inDirectory(realOrClean(t.Root), realOrClean(t.ProjectRoot)) {
		return errors.New("Could not verify the task folder's location.")
	}
	var recordedRoot string
	if err := s.db.QueryRow("SELECT real_root FROM task_folders WHERE root=?", t.Root).Scan(&recordedRoot); err != nil {
		return err
	}
	if info, err := os.Lstat(t.Root); err == nil && (info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || realOrClean(t.Root) != recordedRoot) {
		return errors.New("Could not verify the task folder's location.")
	}
	return nil
}
