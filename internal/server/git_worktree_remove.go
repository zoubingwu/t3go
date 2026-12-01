package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

func removeGitWorktree(ctx context.Context, cwd, target string, force bool) error {
	args := []string{"-c", "status.showUntrackedFiles=normal", "worktree", "remove"}
	if force {
		args = append(args, "--force")
	}
	args = append(args, "--", target)
	restore, err := normalizeAnnexGitfile(ctx, cwd, target)
	if err != nil {
		return err
	}
	defer restore()
	if runtime.GOOS == "windows" {
		if info, e := os.Stat(filepath.Join(target, ".git")); e == nil && info.Mode().IsRegular() {
			if err = removeWindowsCheckout(ctx, cwd, target, force); err != nil {
				return err
			}
			args = []string{"worktree", "remove", "--force", "--force", "--", target}
		}
	}
	o := gitRun(ctx, cwd, 2*time.Minute, args...)
	if o.code == 0 {
		removeWorktreeLinks(target)
		return nil
	}
	if _, err := os.Lstat(target); errors.Is(err, os.ErrNotExist) && (strings.Contains(o.stderr, "is not a working tree") || strings.Contains(o.stderr, "cannot remove working tree")) {
		gitRun(ctx, cwd, 10*time.Second, "worktree", "prune")
		return nil
	}
	f := o.failure("GitVcsDriver.removeWorktree", cwd, "git worktree remove failed", len(args))
	delete(f.value, "reason")
	return f
}

func removeRefusal(cwd, detail string) error {
	return &rpcFailure{object{"_tag": "GitCommandError", "operation": "GitVcsDriver.removeWorktree", "command": "git worktree remove", "cwd": cwd, "detail": "fatal: " + detail}}
}

func normalizeAnnexGitfile(ctx context.Context, cwd, target string) (func(), error) {
	nothing := func() {}
	file := filepath.Join(target, ".git")
	link, err := os.Readlink(file)
	if err != nil {
		return nothing, nil
	}
	admin := resolveFrom(target, link)
	common := gitRead(ctx, cwd, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if common == "" || !equalExistingPath(filepath.Dir(admin), filepath.Join(common, "worktrees")) {
		return nothing, nil
	}
	back, err := os.ReadFile(filepath.Join(admin, "gitdir"))
	if err != nil || !equalExistingPath(filepath.Dir(resolveFrom(admin, strings.TrimSpace(string(back)))), target) {
		return nothing, nil
	}
	if err = os.Remove(file); err != nil {
		return nothing, removeRefusal(cwd, fmt.Sprintf("failed to replace '%s'", file))
	}
	restore := func() {
		if folderDirectory(target) {
			if raw, e := os.ReadFile(file); e == nil && string(raw) == "gitdir: "+admin+"\n" {
				_ = os.Remove(file)
			}
			if e := os.Symlink(link, file); e != nil {
				if f, e := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644); e == nil {
					_, _ = f.WriteString("gitdir: " + admin + "\n")
					_ = f.Close()
				}
			}
		}
	}
	if err = os.WriteFile(file, []byte("gitdir: "+admin+"\n"), 0644); err != nil {
		restore()
		return nothing, removeRefusal(cwd, fmt.Sprintf("failed to replace '%s'", file))
	}
	return restore, nil
}

func removeWindowsCheckout(ctx context.Context, cwd, target string, force bool) error {
	bad := removeRefusal(cwd, fmt.Sprintf("'%s' is not a working tree", target))
	file := filepath.Join(target, ".git")
	admin := gitRead(ctx, target, "rev-parse", "--absolute-git-dir")
	common := gitRead(ctx, cwd, "rev-parse", "--path-format=absolute", "--git-common-dir")
	back, err := os.ReadFile(filepath.Join(admin, "gitdir"))
	if admin == "" || common == "" || err != nil || !equalExistingPath(resolveFrom(admin, strings.TrimSpace(string(back))), file) || !equalExistingPath(filepath.Dir(admin), filepath.Join(common, "worktrees")) {
		return bad
	}
	lock := filepath.Join(admin, "locked")
	if _, err = os.Stat(lock); err == nil {
		msg := "cannot remove a locked working tree"
		if b, e := os.ReadFile(lock); e == nil && strings.TrimSpace(string(b)) != "" {
			msg += ", lock reason: " + strings.TrimSpace(string(b))
		} else {
			msg += ";"
		}
		return removeRefusal(cwd, msg+"\nuse 'remove -f -f' to override or unlock first")
	} else if !errors.Is(err, os.ErrNotExist) {
		return removeRefusal(cwd, fmt.Sprintf("cannot inspect the lock of '%s'", target))
	}
	if !force {
		present := func(path string) bool { _, e := os.Stat(path); return !errors.Is(e, os.ErrNotExist) }
		module := removeRefusal(cwd, "working trees containing submodules cannot be moved or removed")
		if present(filepath.Join(admin, "modules")) {
			return module
		}
		opts := gitOptions{limit: 64 << 20, env: []string{"GIT_DIR=" + file, "GIT_WORK_TREE=" + target}}
		index := gitExec(ctx, target, 30*time.Second, opts, "ls-files", "--stage", "-z")
		if index.code != 0 || index.outputClipped {
			return bad
		}
		for record := range strings.SplitSeq(index.stdout, "\x00") {
			if strings.HasPrefix(record, "160000 ") {
				_, sub, _ := strings.Cut(record, "\t")
				if present(filepath.Join(target, sub, ".git")) {
					return module
				}
			}
		}
		status := gitExec(ctx, target, 30*time.Second, opts, "-c", "status.showUntrackedFiles=normal", "status", "--porcelain", "--ignore-submodules=none")
		if status.code != 0 || status.stdout != "" {
			return removeRefusal(cwd, fmt.Sprintf("'%s' contains modified or untracked files, use --force to delete it", target))
		}
	}
	saved, err := os.ReadFile(file)
	if err != nil {
		return bad
	}
	if err = os.RemoveAll(target); err != nil {
		if _, e := os.Lstat(file); errors.Is(e, os.ErrNotExist) {
			_ = os.WriteFile(file, saved, 0644)
		}
		return removeRefusal(cwd, fmt.Sprintf("failed to delete '%s'", target))
	}
	return nil
}

// Only unlink links and empty directories left behind by Git.
func removeWorktreeLinks(path string) bool {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	if err != nil {
		return false
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return os.Remove(path) == nil
	}
	if !info.IsDir() || folderExists(filepath.Join(path, ".git")) {
		return false
	}
	names, err := os.ReadDir(path)
	if err != nil {
		return false
	}
	empty := true
	for _, n := range names {
		if !removeWorktreeLinks(filepath.Join(path, n.Name())) {
			empty = false
		}
	}
	return empty && os.Remove(path) == nil
}
