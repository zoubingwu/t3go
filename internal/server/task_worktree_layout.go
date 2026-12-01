package server

import (
	"context"
	"errors"
	"fmt"
	"hash/maphash"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

func taskActionError(cwd, action string, err error) error {
	method := "add"
	if action == "remove" {
		method = "remove"
	}
	return &rpcFailure{object{"_tag": "GitCommandError", "cwd": cwd, "operation": "TaskFolders." + action, "command": "git worktree " + method, "detail": taskErrorDetail(err)}}
}
func taskErrorDetail(err error) string {
	var f *rpcFailure
	if errors.As(err, &f) {
		if d := rawString(f.value, "detail"); d != "" {
			return d
		}
	}
	return err.Error()
}
func (s *Server) layoutText(t taskCheckout, kind string, allowed bool) (string, error) {
	text := rawString(asObject(projectFile(t.ProjectRoot)["worktreeLayout"]), kind)
	if text == "" {
		return "", nil
	}
	prefix := "This project lays out its worktrees with its own command (worktreeLayout in t3.json), "
	if !allowed {
		return "", errors.New(prefix + "which this request is not permitted to run.")
	}
	if t.layoutRefusal != nil {
		if reason := t.layoutRefusal(); reason != "" {
			return "", errors.New(prefix + reason)
		}
	}
	if s.policy != nil && asObject(s.policy.data["limits"])["worktreeLayoutCommands"] == false {
		return "", fmt.Errorf("%sand %s's policy does not allow project worktree layout commands.", prefix, s.policy.data["organization"])
	}
	var hash string
	if err := s.db.QueryRow("SELECT command_hash FROM layout_command_approvals WHERE project_id=? AND kind=?", t.ProjectID, kind).Scan(&hash); err != nil || hash != layoutCommandHash(text) {
		return "", errors.New(prefix + "which nobody has approved as it is written now. Review and approve it in the web or desktop app, under Worktree layout in the project's settings or when starting a worktree thread there.")
	}
	return text, nil
}
func (s *Server) runTaskLayout(ctx context.Context, t taskCheckout, kind, text, branch, base string, repos []string, allowed bool, prepare func(), started *bool) error {
	slot := &s.layoutLocks[maphash.String(gitSlotSeed, t.ProjectRoot)%uint64(len(s.layoutLocks))]
	slot.Lock()
	defer slot.Unlock()
	if prepare != nil {
		prepare()
	}
	current, err := s.layoutText(t, kind, allowed)
	if err != nil {
		return err
	}
	if current != text {
		return errors.New("This project lays out its worktrees with its own command (worktreeLayout in t3.json), which changed while this request waited for its turn. Try again.")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if started != nil {
		*started = true
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	shell := "sh"
	args := []string{"-c", text}
	if runtime.GOOS == "windows" {
		shell = filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe")
		args = []string{"/d", "/s", "/c", text}
	}
	cmd := exec.CommandContext(ctx, shell, args...)
	cmd.Dir = t.ProjectRoot
	cmd.Env = append(cleanRepositoryEnvironment(), "T3_PROJECT_ROOT="+t.ProjectRoot, "T3_WORKTREE_ROOT="+t.Root, "T3_WORKTREE_PROJECT_PATH="+t.ProjectPath, "T3_WORKTREE_BRANCH="+branch, "T3_WORKTREE_BASE="+base, "T3_WORKTREE_REPOSITORIES="+strings.Join(repos, "\n"))
	isolateWorktreeProcess(cmd)
	if err = cmd.Run(); err != nil {
		prefix := "The project's worktree layout command failed: "
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("%sVCS process timed out in TaskFolders.worktreeLayout: %s (%s) after 600000ms", prefix, shell, t.ProjectRoot)
		}
		if cmd.ProcessState == nil {
			return fmt.Errorf("%sVCS process failed to spawn in TaskFolders.worktreeLayout: %s (%s)", prefix, shell, t.ProjectRoot)
		}
		return errors.New(prefix + "Process exited with a non-zero status.")
	}
	return nil
}
func linkTaskProject(source, target, root string, tracked []taskRepository) error {
	if err := os.MkdirAll(target, 0755); err != nil {
		return err
	}
	names, err := os.ReadDir(source)
	if err != nil {
		return err
	}
	for _, n := range names {
		src, dst := filepath.Join(source, n.Name()), filepath.Join(target, n.Name())
		if n.Name() == ".git" || src == root {
			continue
		}
		skip, descend := false, false
		for _, r := range tracked {
			if src == r.Path {
				skip = true
				break
			}
			descend = descend || inDirectory(src, r.Path)
		}
		if skip {
			continue
		}
		if _, e := os.Lstat(dst); e == nil {
			continue
		}
		if descend {
			err = linkTaskProject(src, dst, root, tracked)
		} else {
			err = os.Symlink(src, dst)
		}
		if err != nil {
			return err
		}
	}
	return nil
}
func adoptTaskRepo(ctx context.Context, repo taskRepository, branch string) error {
	if !registeredTaskWorktree(ctx, repo.Path, repo.Checkout) {
		return fmt.Errorf("%s is not a Git worktree of %s", repo.Checkout, repo.Path)
	}
	if gitRead(ctx, repo.Checkout, "symbolic-ref", "-q", "HEAD") != "refs/heads/"+branch {
		return fmt.Errorf("%s is not on the branch %s", repo.Checkout, branch)
	}
	return nil
}
func registeredTaskWorktree(ctx context.Context, source, target string) bool {
	info, e := os.Stat(filepath.Join(target, ".git"))
	if e != nil || !info.Mode().IsRegular() {
		return false
	}
	common := gitRead(ctx, source, "rev-parse", "--path-format=absolute", "--git-common-dir")
	admin := gitRead(ctx, target, "rev-parse", "--absolute-git-dir")
	if common == "" || admin == "" || !equalExistingPath(filepath.Dir(admin), filepath.Join(common, "worktrees")) {
		return false
	}
	back, e := os.ReadFile(filepath.Join(admin, "gitdir"))
	return e == nil && equalExistingPath(resolveFrom(admin, strings.TrimSpace(string(back))), filepath.Join(target, ".git"))
}
