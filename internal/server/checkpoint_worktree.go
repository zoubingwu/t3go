package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

func (s *Server) managedRestorePath(settings object, work string) bool {
	if !filepath.IsAbs(work) || filepath.Clean(work) != work {
		return false
	}
	candidates := append([]any{"", settings["worktreesDirectory"]}, arrayField(settings, "previousWorktreesDirectories")...)
	for _, setting := range candidates {
		raw, ok := setting.(string)
		if !ok {
			continue
		}
		dir := worktreeDirectory(s, object{"worktreesDirectory": raw})
		if dir == "" {
			continue
		}
		root := reservationPath(dir)
		if filepath.Dir(root) == root {
			continue
		}
		rel, err := filepath.Rel(root, reservationPath(work))
		if err == nil && filepath.IsLocal(rel) && len(strings.Split(rel, string(filepath.Separator))) == 2 {
			return true
		}
	}
	return false
}

func recreateCheckout(ctx context.Context, source, target, branch, modules string) error {
	if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		return err
	}
	if _, err := checkpointGit(ctx, source, gitOptions{}, "worktree", "prune"); err != nil {
		return err
	}
	return createGitWorktree(ctx, gitInput{cwd: source, name: branch}, target, modules)
}

func (s *Server) prepareRewindWorktree(r *conversationRewind) error {
	work, branch := rawString(r.thread, "worktreePath"), rawString(r.thread, "branch")
	if work == "" || branch == "" {
		return nil
	}
	settings, err := readSettingsData(s.settingsPath())
	if err != nil {
		return err
	}
	project := rawString(r.thread, "projectId")
	modules := submoduleSetting(settings, project)
	if r.point.task != nil {
		t, err := s.findTask(work)
		if err != nil {
			return err
		}
		if t == nil {
			return errors.New("The thread's repositories could not be read.")
		}
		if err = s.checkTaskLocation(t); err != nil {
			return err
		}
		repos := slices.Clone(t.Repositories)
		if t.ProjectIsWorktree {
			repos = append(repos, taskRepository{Path: t.ProjectRoot, Checkout: t.ProjectPath})
		} else if !folderExists(t.ProjectPath) {
			_, tracked, found, cause := s.storedFolderProject(project)
			if cause != nil {
				return fmt.Errorf("read task folders: %v", cause)
			}
			if !found {
				return errors.New("project is missing")
			}
			excluded := slices.Clone(repos)
			for _, v := range projectFolders(t.ProjectRoot, tracked) {
				src := rawString(asObject(v), "path")
				if folderState(src) == "git" {
					excluded = append(excluded, taskRepository{Path: src})
				}
			}
			if err = linkTaskProject(t.ProjectRoot, t.ProjectPath, t.Root, excluded); err != nil {
				return err
			}
		}
		slices.SortStableFunc(repos, func(a, b taskRepository) int { return len(a.Checkout) - len(b.Checkout) })
		for _, repo := range repos {
			if repo.Checkout != t.mapped(repo.Path) || !safeTaskDestination(t.Root, repo.Checkout) {
				return errors.New("Could not verify the task folder's location.")
			}
			if folderExists(filepath.Join(repo.Checkout, ".git")) {
				if !registeredTaskWorktree(s.ctx, repo.Path, repo.Checkout) {
					return fmt.Errorf("%s holds a checkout that is not a worktree of %s. Move it away to restore the thread's worktree.", repo.Checkout, repo.Path)
				}
			} else if err = recreateCheckout(s.ctx, repo.Path, repo.Checkout, branch, modules); err != nil {
				return err
			}
		}
		return nil
	}
	if folderExists(filepath.Join(work, ".git")) || !s.managedRestorePath(settings, work) {
		return nil
	}
	var source string
	err = s.exportReaders.QueryRow("SELECT workspace_root FROM projection_projects WHERE project_id=?", project).Scan(&source)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !folderExists(work) {
		return recreateCheckout(s.ctx, source, work, branch, modules)
	}
	tx, err := s.exportReaders.BeginTx(s.ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	safe, err := isolatedRestore(tx, r.thread, r.point.scope, nil)
	tx.Rollback()
	if err != nil {
		return err
	}
	if !safe {
		return errors.New(sharedRestoreMessage)
	}
	aside, err := os.MkdirTemp(filepath.Dir(work), ".t3-replaced-")
	if err != nil {
		return err
	}
	saved := filepath.Join(aside, "folder")
	if err = os.Rename(work, saved); err != nil {
		_ = os.Remove(aside)
		return err
	}
	if err = recreateCheckout(s.ctx, source, work, branch, modules); err != nil {
		// Retain the original directory if replacing the failed checkout cannot be completed.
		if cleanup := os.RemoveAll(work); cleanup != nil {
			return errors.Join(err, fmt.Errorf("restore original files from %s: %w", saved, cleanup))
		}
		if restore := os.Rename(saved, work); restore != nil {
			return errors.Join(err, fmt.Errorf("restore original files from %s: %w", saved, restore))
		}
	}
	cleanup := os.RemoveAll(aside)
	return errors.Join(err, cleanup)
}
