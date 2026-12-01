package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Recovery uses local refs, including previously fetched tracking refs.
func recoveryWorktreeRef(ctx context.Context, source, branch string) (gitInput, bool) {
	r := gitInput{cwd: source, name: branch}
	if gitRun(ctx, source, 0, "show-ref", "--verify", "--quiet", "refs/heads/"+branch).code == 0 {
		return r, true
	}
	r.newRef = branch
	remote := primaryWorktreeRemote(ctx, source)
	ref := "refs/remotes/" + remote + "/" + branch
	commit := func(ref string) string {
		return gitRead(ctx, source, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	}
	if remote != "" && commit(ref) != "" {
		r.name = ref
		return r, true
	}
	if local := gitRead(ctx, source, "symbolic-ref", "--quiet", "HEAD"); strings.HasPrefix(local, "refs/heads/") {
		r.name, r.baseRef = local, local
		return r, true
	}
	if remote != "" {
		ref = "refs/remotes/" + remote + "/HEAD"
		if oid := commit(ref); oid != "" {
			r.name, r.baseRef = oid, ref
			return r, true
		}
	}
	r.name = "HEAD"
	return r, commit("HEAD") != ""
}

func recreateThreadCheckout(ctx context.Context, source, target, branch, modules string) error {
	fail := func() error {
		return fmt.Errorf("Could not recreate the worktree for branch '%s' at %s.", branch, target)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		return fail()
	}
	if gitRun(ctx, source, 0, "worktree", "prune").code != 0 {
		return fail()
	}
	r, ok := recoveryWorktreeRef(ctx, source, branch)
	if !ok {
		return fmt.Errorf("Could not recreate branch '%s' at %s: the project workspace has no commit to start it from.", branch, target)
	}
	if err := createGitWorktree(ctx, r, target, modules); err != nil {
		return fail()
	}
	return nil
}

// The folder itself can be a terminal's cwd. Remove only recognized build directories.
func leftoverEntries(path string) ([]string, bool) {
	if _, err := os.Stat(filepath.Join(path, ".git")); !errors.Is(err, os.ErrNotExist) {
		return nil, false
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, false
	}
	var leftovers []string
	for _, entry := range entries {
		if entry.Name() != "node_modules" && entry.Name() != ".next" {
			return nil, false
		}
		name := filepath.Join(path, entry.Name())
		info, err := os.Stat(name)
		if err != nil || !info.IsDir() {
			return nil, false
		}
		leftovers = append(leftovers, name)
	}
	return leftovers, true
}

func (s *Server) restoreSendWorkspace(ctx context.Context, thread object) error {
	work := rawString(thread, "worktreePath")
	if work == "" {
		return nil
	}
	release, err := s.worktreeLeases.acquire(ctx, reservationPath(work))
	if err != nil {
		return err
	}
	defer release()
	if thread["branch"] == nil {
		s.restoreScratchFolder(thread)
		return nil
	}
	settings, _ := readSettingsData(s.settingsPath())
	if !s.managedRestorePath(settings, work) {
		return nil
	}
	var leftovers []string
	if _, err = os.Stat(work); !errors.Is(err, os.ErrNotExist) {
		var eligible bool
		if leftovers, eligible = leftoverEntries(work); !eligible {
			return nil
		}
	}
	project, branch := rawString(thread, "projectId"), rawString(thread, "branch")
	var source string
	err = s.exportReaders.QueryRowContext(ctx, "SELECT workspace_root FROM projection_projects WHERE project_id=? AND deleted_at IS NULL", project).Scan(&source)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, path := range leftovers {
		if err := os.RemoveAll(path); err != nil {
			return fmt.Errorf("Could not recreate the worktree for branch '%s' at %s.", branch, work)
		}
	}
	return recreateThreadCheckout(ctx, source, work, branch, submoduleSetting(settings, project))
}
