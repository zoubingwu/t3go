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
		return s.restoreTaskCheckouts(s.ctx, t, func(repo taskRepository) error {
			return recreateCheckout(s.ctx, repo.Path, repo.Checkout, branch, modules)
		})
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
