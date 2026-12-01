package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

func worktreeError(cwd, command, detail string) error {
	return &rpcFailure{object{"_tag": "GitCommandError", "operation": "GitVcsDriver.createWorktree", "cwd": cwd, "command": command, "detail": detail}}
}
func worktreeDirectory(s *Server, settings object) string {
	p := rawString(settings, "worktreesDirectory")
	if p == "" {
		return filepath.Join(s.Base, "worktrees")
	}
	p = expandHome(p)
	if !filepath.IsAbs(p) {
		return ""
	}
	p = filepath.Clean(p)
	if filepath.Dir(p) == p {
		return ""
	}
	return p
}
func worktreeBasename(branch, identity string) string {
	prefix := strings.ReplaceAll(branch, "/", "-")
	for i, r := range prefix {
		if i+utf8.RuneLen(r) > 23 {
			prefix = prefix[:i]
			break
		}
	}
	sum := sha256.Sum256([]byte(identity))
	return prefix + "-" + hex.EncodeToString(sum[:8])
}
func freeWorktreePath(parent, repo, branch, identity string) string {
	base := filepath.Join(parent, repo, worktreeBasename(branch, identity))
	for i := 1; ; i++ {
		p := base
		if i > 1 {
			p = fmt.Sprintf("%s-%d", base, i)
		}
		if !folderExists(p) {
			return p
		}
	}
}

func (s *Server) worktreeCall(ctx context.Context, tag string, r gitInput, permitLayout bool) (any, error) {
	if tag == "vcs.removeWorktree" {
		key := resolveFrom(absDir(r.cwd), r.path)
		release, err := s.worktreeLeases.acquire(ctx, reservationPath(key))
		if err != nil {
			return nil, err
		}
		defer release()
		if handled, err := s.removeTaskWorktree(ctx, r, permitLayout); handled || err != nil {
			if err == nil {
				s.changedStatus(r.path)
			}
			return nil, err
		}
	} else if r.newRef != "" {
		if result, err := s.createTaskWorktree(ctx, r, permitLayout); result != nil || err != nil {
			if err == nil {
				s.changedStatus(r.cwd)
			}
			return result, err
		}
	}
	common := gitRead(ctx, r.cwd, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if common == "" || gitRead(ctx, r.cwd, "rev-parse", "--show-toplevel") == "" {
		return nil, gitRouteFailure("GitWorkflowService."+strings.TrimPrefix(tag, "vcs."), r.cwd)
	}
	common = realOrClean(common)
	defer s.branches.slot(common).invalidated.Store(true)
	if tag == "vcs.removeWorktree" {
		target := resolveFrom(absDir(r.cwd), r.path)
		if err := removeGitWorktree(ctx, r.cwd, target, r.force); err != nil {
			return nil, err
		}
		s.changedStatus(target)
		s.refreshBranch(target)
		return nil, nil
	}
	var project string
	_ = s.db.QueryRow("SELECT project_id FROM projection_projects WHERE workspace_root=? AND deleted_at IS NULL LIMIT 1", r.cwd).Scan(&project)
	return s.createStandaloneWorktree(ctx, r, common, project)
}
func (s *Server) createStandaloneWorktree(ctx context.Context, r gitInput, common, project string) (object, error) {
	return s.claimStandaloneWorktree(ctx, r, common, project, nil)
}

func (s *Server) claimStandaloneWorktree(ctx context.Context, r gitInput, common, project string, claimed func(string)) (object, error) {
	settings, _ := s.settings()
	branch := r.newRef
	if branch == "" {
		branch = r.name
	}
	if err := validateWorktreeRefs(r); err != nil {
		return nil, err
	}
	parent := worktreeDirectory(s, settings)
	if parent == "" {
		return nil, worktreeError(r.cwd, "git worktree add", fmt.Sprintf("The worktree location %q must be an absolute folder on this machine, not a drive root. Change it in Settings → Worktrees.", rawString(settings, "worktreesDirectory")))
	}
	target := freeWorktreePath(parent, filepath.Base(absDir(r.cwd)), branch, common+"\x00"+branch)
	if err := claimGitWorktree(ctx, r, target, submoduleSetting(settings, project), claimed); err != nil {
		return nil, err
	}
	s.changedStatus(r.cwd)
	return object{"worktree": object{"path": target, "refName": branch}}, nil
}

func validateWorktreeRefs(r gitInput) error {
	for _, name := range []string{r.name, r.newRef} {
		if name != "-" && strings.HasPrefix(name, "-") {
			return worktreeError(r.cwd, "git", "Ref names cannot start with '-'.")
		}
	}
	return nil
}
func submoduleSetting(settings object, id string) string {
	entry := asObject(asObject(settings["projectSettingsOverrides"])[id])
	if v := rawString(entry, "worktreeSubmodules"); v != "" {
		return v
	}
	return rawString(settings, "worktreeSubmodules")
}
func projectFileAt(ctx context.Context, cwd, ref string) object {
	o := gitRun(ctx, cwd, 10*time.Second, "show", ref+":t3.json")
	var doc object
	if o.code != 0 || o.outputClipped || json.Unmarshal(lenientJSON([]byte(o.stdout)), &doc) != nil {
		return nil
	}
	return decodeProjectFile(doc)
}
func worktreePatterns(ctx context.Context, cwd, ref string) (*string, error) {
	start := ref
	if ref == "-" {
		start = "@{-1}"
	}
	file := rawString(projectFileAt(ctx, cwd, start), "worktreeSparsePatternsPath")
	if file == "" {
		return nil, nil
	}
	p := file
	for strings.HasPrefix(p, "./") {
		p = p[2:]
	}
	if !slices.Contains(strings.Split(p, "/"), "..") {
		o := gitRun(ctx, cwd, 10*time.Second, "cat-file", "blob", start+":"+p)
		if o.code == 0 && !o.outputClipped {
			return &o.stdout, nil
		}
	}
	return nil, worktreeError(cwd, "git worktree add", fmt.Sprintf("t3.json names the sparse-checkout pattern file %q, which is not a file in %s.", file, ref))
}
func branchConfigWrite(ctx context.Context, cwd string, args ...string) gitOutput {
	for i := 0; ; i++ {
		o := gitRun(ctx, cwd, 10*time.Second, args...)
		if i == 10 || o.code == 0 || !strings.Contains(o.stderr, "could not lock config file") || !strings.Contains(o.stderr, "File exists") {
			return o
		}
		select {
		case <-ctx.Done():
			return o
		case <-time.After(50 * time.Millisecond):
		}
	}
}
func createBranchAt(ctx context.Context, cwd, branch, ref, operation, detail string) error {
	if ref == "-" {
		ref = "@{-1}"
	}
	o := gitRun(ctx, cwd, 10*time.Second, "branch", "--no-track", "--", branch, ref)
	if o.code != 0 {
		return o.failure(operation, cwd, detail, 5)
	}
	start := gitRead(ctx, cwd, "rev-parse", "--symbolic-full-name", ref)
	if strings.HasPrefix(start, "refs/remotes/") {
		branchConfigWrite(ctx, cwd, "branch", "--set-upstream-to="+start, "--", branch)
	}
	return nil
}

func storeWorktreeBase(ctx context.Context, r gitInput) {
	if r.baseRef == "" || r.newRef == "" {
		return
	}
	ref := gitRead(ctx, r.cwd, "rev-parse", "--symbolic-full-name", "--verify", "--end-of-options", r.baseRef)
	if ref == "" {
		remote := primaryWorktreeRemote(ctx, r.cwd)
		candidate := "refs/remotes/" + remote + "/" + r.baseRef
		if remote != "" && gitRead(ctx, r.cwd, "rev-parse", "--verify", "--end-of-options", candidate) != "" {
			ref = candidate
		}
	}
	name, local := strings.CutPrefix(ref, "refs/heads/")
	if !local {
		short, ok := strings.CutPrefix(ref, "refs/remotes/")
		if !ok {
			return
		}
		name = ""
		for _, remote := range strings.Split(gitRead(ctx, r.cwd, "remote"), "\n") {
			if v, ok := strings.CutPrefix(short, remote+"/"); ok && (name == "" || len(v) < len(name)) {
				name = v
			}
		}
		if name == "" {
			return
		}
	}
	key := "branch." + r.newRef + ".t3-merge-base"
	branchConfigWrite(ctx, r.cwd, "config", key, name)
	if !local {
		branchConfigWrite(ctx, r.cwd, "config", key+"-ref", ref)
	}
}

func primaryWorktreeRemote(ctx context.Context, cwd string) string {
	remotes := strings.Split(gitRead(ctx, cwd, "remote"), "\n")
	if slices.Contains(remotes, "origin") {
		return "origin"
	}
	return remotes[0]
}

func createGitWorktree(ctx context.Context, r gitInput, target, submodules string) error {
	return claimGitWorktree(ctx, r, target, submodules, nil)
}

func claimGitWorktree(ctx context.Context, r gitInput, target, submodules string, claimed func(string)) error {
	if err := validateWorktreeRefs(r); err != nil {
		return err
	}
	patterns, err := worktreePatterns(ctx, r.cwd, r.name)
	if err != nil {
		return err
	}
	ref := r.name
	reason := ""
	if r.newRef != "" {
		help := gitRun(ctx, r.cwd, 5*time.Second, "worktree", "add", "-h")
		if strings.Contains(help.stdout+help.stderr, "--reason") {
			reason = "t3-create-" + uuid.NewString()
		}
		if err = createBranchAt(ctx, r.cwd, r.newRef, r.name, "GitVcsDriver.createWorktree.createBranch", "git branch failed"); err != nil {
			return err
		}
		ref = r.newRef
	}
	workers := gitRead(ctx, r.cwd, "config", "--get", "checkout.workers")
	if workers == "" {
		workers = "0"
	}
	args := []string{"-c", "checkout.workers=" + workers, "worktree", "add"}
	if patterns != nil {
		args = append(args, "--no-checkout")
	}
	if reason != "" {
		args = append(args, "--lock", "--reason", reason)
	}
	args = append(args, "--", target, ref)
	opts := gitOptions{limit: 16 << 20, worktreeProcess: true}
	if r.setup != nil {
		opts.env = []string{"GIT_PROGRESS_DELAY=0"}
		opts.stderrLine = r.setup.checkoutProgress
	}
	addOptions := opts
	if patterns != nil {
		addOptions.stderrLine = nil
	}
	o := gitExec(ctx, r.cwd, 0, addOptions, args...)
	if o.code != 0 {
		err = o.failure("GitVcsDriver.createWorktree", r.cwd, "git worktree add failed", len(args))
	}
	sparseFailed := false
	if err == nil && patterns != nil {
		o = gitExec(ctx, target, 0, gitOptions{stdin: *patterns, limit: 16 << 20}, "sparse-checkout", "set", "--no-cone", "--stdin")
		if o.code != 0 {
			err = o.failure("GitVcsDriver.createWorktree.sparseCheckout", target, "Git command exited with a non-zero status.", 4)
		} else {
			o = gitExec(ctx, target, 0, opts, "-c", "checkout.workers="+workers, "checkout")
			if o.code != 0 {
				err = o.failure("GitVcsDriver.createWorktree.checkout", target, "git checkout failed", 3)
			}
		}
		sparseFailed = err != nil
	}
	cleanup := context.WithoutCancel(ctx)
	if reason != "" {
		releaseWorktreeRegistration(cleanup, r.cwd, reason, err != nil && (ctx.Err() != nil || sparseFailed))
	}
	if sparseFailed && reason == "" {
		_ = removeGitWorktree(cleanup, r.cwd, target, true)
	}
	if err != nil {
		if r.newRef != "" {
			gitRun(cleanup, r.cwd, 10*time.Second, "branch", "-D", "--", r.newRef)
		}
		return err
	}
	if claimed != nil {
		claimed(target)
	}
	initializeWorktreeSubmodules(ctx, target, submodules, r.setup)
	gitRun(ctx, target, 5*time.Minute, "update-index", "-q", "--refresh", "--force-write-index")
	storeWorktreeBase(ctx, r)
	return nil
}

func releaseWorktreeRegistration(ctx context.Context, cwd, reason string, remove bool) {
	common := gitRead(ctx, cwd, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if common == "" {
		return
	}
	parent := filepath.Join(common, "worktrees")
	entries, _ := os.ReadDir(parent)
	for _, entry := range entries {
		admin := filepath.Join(parent, entry.Name())
		lock, err := os.ReadFile(filepath.Join(admin, "locked"))
		if err != nil || strings.TrimRight(string(lock), "\r\n") != reason {
			continue
		}
		pointer, err := os.ReadFile(filepath.Join(admin, "gitdir"))
		if err != nil || len(pointer) == 0 {
			continue
		}
		registered := filepath.Dir(resolveFrom(admin, strings.TrimRight(string(pointer), "\r\n")))
		if gitRun(ctx, cwd, 10*time.Second, "worktree", "unlock", "--", registered).code == 0 && remove {
			_ = removeGitWorktree(ctx, cwd, registered, true)
		}
	}
}

func initializeWorktreeSubmodules(ctx context.Context, target, mode string, track *worktreeSetup) {
	if gitRun(ctx, target, 5*time.Second, "cat-file", "-e", "HEAD:.gitmodules").code != 0 {
		return
	}
	source := "settings"
	if mode == "" {
		source = "t3.json"
		mode = rawString(projectFileAt(ctx, target, "HEAD"), "worktreeSubmodules")
	}
	if mode == "none" {
		track.stage("submodules", "skipped", "disabled in "+source)
		return
	}
	args := []string{"submodule", "update", "--init"}
	if mode != "top-level" {
		args = append(args, "--recursive")
	}
	options := gitOptions{limit: 16 << 20, worktreeProcess: true}
	track.stage("checkout", "done", nil)
	track.stage("submodules", "running", nil)
	op := "GitVcsDriver.createWorktree.initSubmodules"
	result := gitExec(ctx, target, 0, options, "submodule", "init")
	if track != nil {
		options.stdoutLine, options.stderrLine = track.submoduleProgress, track.submoduleProgress
		options.env = []string{"LANGUAGE=C"}
		args = append(args, "--progress")
	}
	if result.code == 0 {
		op = "GitVcsDriver.createWorktree.updateSubmodules"
		result = gitExec(ctx, target, 0, options, args...)
	}
	if result.code == 0 {
		track.stage("submodules", "done", nil)
		return
	}
	if ctx.Err() != nil {
		return
	}
	if track != nil {
		problem := result.failure(op, target, "Git command exited with a non-zero status.", len(args))
		defer track.stage("submodules", "warning", clampProgressText(rawString(gitPullCause(problem), "message"), 200))
	}
	// A failed clone can leave other submodules cloned but not checked out.
	paths := gitRead(ctx, target, "config", "-z", "--blob", "HEAD:.gitmodules", "--get-regexp", `^submodule\..*\.path$`)
	var cloned []string
	for _, record := range strings.Split(paths, "\x00") {
		_, path, ok := strings.Cut(record, "\n")
		if ok && filepath.IsLocal(path) && folderExists(filepath.Join(target, path, ".git")) {
			cloned = append(cloned, path)
		}
	}
	if len(cloned) > 0 {
		args = append(args, "--force", "--")
		gitExec(ctx, target, 0, options, append(args, cloned...)...)
	}
}
