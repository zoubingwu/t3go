package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

func (s *Server) restoreTaskCheckouts(ctx context.Context, t *taskCheckout, recreate func(taskRepository) error) error {
	repos := slices.Clone(t.Repositories)
	if !t.ProjectIsWorktree && !folderExists(t.ProjectPath) {
		_, tracked, found, cause := s.storedFolderProject(t.ProjectID)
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
		if err := linkTaskProject(t.ProjectRoot, t.ProjectPath, t.Root, excluded); err != nil {
			return err
		}
	}
	slices.SortStableFunc(repos, func(a, b taskRepository) int {
		return strings.Count(a.Checkout, string(filepath.Separator)) - strings.Count(b.Checkout, string(filepath.Separator))
	})
	if t.ProjectIsWorktree {
		repos = slices.Insert(repos, 0, taskRepository{Path: t.ProjectRoot, Checkout: t.ProjectPath})
	}
	for _, repo := range repos {
		if repo.Checkout != t.mapped(repo.Path) || !safeTaskDestination(t.Root, repo.Checkout) {
			return errors.New("Could not verify the task folder's location.")
		}
		if folderExists(filepath.Join(repo.Checkout, ".git")) {
			if !registeredTaskWorktree(ctx, repo.Path, repo.Checkout) {
				return fmt.Errorf("%s holds a checkout that is not a worktree of %s. Move it away to restore the thread's worktree.", repo.Checkout, repo.Path)
			}
		} else if err := recreate(repo); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) restoreTaskWorkspace(ctx context.Context, t *taskCheckout, thread object, modules string) error {
	if err := s.checkTaskLocation(t); err != nil {
		return err
	}
	if err := s.forgetIgnoredClones(t); err != nil {
		return err
	}
	branch := rawString(thread, "branch")
	missing := !folderExists(t.ProjectPath)
	paths := make([]string, 0, len(t.Repositories))
	for _, repo := range t.Repositories {
		if repo.Checkout != t.mapped(repo.Path) || !safeTaskDestination(t.Root, repo.Checkout) {
			return errors.New("Could not verify the task folder's location.")
		}
		paths = append(paths, repo.Path)
		missing = missing || !folderExists(repo.Checkout)
	}
	if missing {
		link := asObject(thread["linkOrigin"])
		allowed := link == nil || link["access"] == "full-access"
		if text, err := s.layoutText(*t, "create", allowed); err == nil && text != "" {
			if err := os.MkdirAll(t.Root, 0755); err != nil {
				return err
			}
			// Approved layouts can leave individual repositories for Git to restore.
			_ = s.runTaskLayout(ctx, *t, "create", text, branch, "", paths, allowed, nil, nil)
		}
	}
	return s.restoreTaskCheckouts(ctx, t, func(repo taskRepository) error {
		entries, _ := leftoverEntries(repo.Checkout)
		for _, entry := range entries {
			if err := os.RemoveAll(entry); err != nil {
				return err
			}
		}
		return recreateThreadCheckout(ctx, repo.Path, repo.Checkout, branch, modules)
	})
}

func (s *Server) forgetIgnoredClones(t *taskCheckout) error {
	ignored := arrayField(projectFile(t.ProjectRoot), "ignoreRepositories")
	if len(ignored) == 0 {
		return nil
	}
	var explicit map[string]bool
	kept := make([]taskRepository, 0, len(t.Repositories))
	for _, repo := range t.Repositories {
		ignoredClone := inDirectory(t.ProjectRoot, repo.Path) && inDirectory(t.ProjectPath, repo.Checkout) && slices.ContainsFunc(ignored, func(v any) bool {
			return inDirectory(resolveFrom(t.ProjectRoot, v.(string)), repo.Path)
		})
		if ignoredClone {
			info, err := os.Lstat(filepath.Join(repo.Checkout, ".git"))
			ignoredClone = err == nil && info.IsDir()
		}
		if ignoredClone {
			if explicit == nil {
				_, stored, found, cause := s.storedFolderProject(t.ProjectID)
				if cause != nil || !found {
					return errors.New("Could not read the project.")
				}
				explicit = map[string]bool{}
				for _, v := range stored {
					folder := asObject(v)
					if folder["discovered"] != true {
						explicit[filepath.Clean(rawString(folder, "path"))] = true
					}
				}
			}
			if !explicit[repo.Path] {
				continue
			}
		}
		kept = append(kept, repo)
	}
	if len(kept) == len(t.Repositories) {
		return nil
	}
	t.Repositories = kept
	return s.putTask(*t)
}
