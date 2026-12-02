package server

import (
	"context"
	"regexp"
	"strings"
	"sync"
)

var pullRefLock = regexp.MustCompile(`(?im)^(?:(?:error|fatal): cannot lock ref\b|fatal: Unable to create ['"].+\.lock['"]:|error: fetching ref \S+ failed: (?:incorrect old value provided|reference already exists)$)`)

func gitTransferFailure(o gitOutput, cwd string, args []string, op, fallback string) *rpcFailure {
	e := o.failure(op, cwd, fallback, len(args))
	msg := strings.ToLower(o.stderr)
	switch {
	case strings.Contains(msg, "authentication failed") || strings.Contains(msg, "could not read username") || strings.Contains(msg, "permission denied (publickey"):
		e.value["reason"] = "authentication_failed"
		e.value["detail"] = "Git could not authenticate with the remote. Check Git credentials or SSH access on the server, then retry."
	case strings.Contains(msg, "could not resolve host") || strings.Contains(msg, "failed to connect"):
		e.value["detail"] = "Git could not reach the remote. Check the server's network connection and remote host, then retry."
	case strings.Contains(msg, "does not appear to be a git repository") || strings.Contains(msg, "repository not found"):
		e.value["reason"] = "remote_unreachable"
		e.value["detail"] = "Git could not access the remote repository. Check the remote URL and repository permissions on the server."
	case pullRefLock.MatchString(o.stderr):
		e.value["detail"] = "Git could not update a local reference. Another Git operation or a stale lock may be blocking the fetch; check the repository on the server, then retry."
	case strings.Contains(msg, "fatal: bad object refs/"):
		e.value["detail"] = "Git found a broken local ref. Check the local repository on the server for a damaged or stray ref, then retry."
	}
	return e
}
func pullGit(ctx context.Context, cwd string) (object, error) {
	if gitRead(ctx, cwd, "rev-parse", "--show-toplevel") == "" {
		return nil, &rpcFailure{object{"_tag": "GitCommandError", "operation": "GitWorkflowService.pullCurrentBranch", "command": "vcs-route", "cwd": cwd, "detail": "Failed to resolve the VCS driver for this Git command.", "cause": namedCause("VcsUnsupportedOperationError", "VCS operation is unsupported for unknown in VcsDriverRegistry.resolve: No supported VCS repository was detected at "+cwd+".", nil)}}
	}
	branch := reviewHead(ctx, cwd)
	fail := func(detail string) error {
		e := reviewError("pullCurrentBranch", cwd, "git", detail)
		e.value["argumentCount"] = 2
		return e
	}
	if branch == "" {
		return nil, fail("Cannot pull from detached HEAD.")
	}
	up := gitRead(ctx, cwd, "rev-parse", "--symbolic-full-name", "@{upstream}")
	up = strings.TrimPrefix(strings.TrimPrefix(up, "refs/remotes/"), "refs/heads/")
	remote := gitRead(ctx, cwd, "config", "--get", "branch."+branch+".remote")
	merges := gitRead(ctx, cwd, "config", "--get-all", "branch."+branch+".merge")
	before := gitRead(ctx, cwd, "rev-parse", "--verify", "--quiet", "HEAD")
	if up == "" && before == "" && remote != "" && merges != "" {
		up = strings.TrimPrefix(merges, "refs/heads/")
		if remote != "." {
			up = remote + "/" + up
		}
	}
	if up == "" {
		return nil, fail("Current branch has no upstream configured. Push with upstream first.")
	}
	args := []string{"pull", "--ff-only"}
	o := gitRun(ctx, cwd, 0, args...)
	if o.code != 0 && pullRefLock.MatchString(o.stderr) && remote != "" && merges != "" && !strings.Contains(merges, "\n") && reviewHead(ctx, cwd) == branch && gitRead(ctx, cwd, "rev-parse", "--verify", "--quiet", "HEAD") == before {
		args = append(args, "--", remote, merges)
		o = gitRun(ctx, cwd, 0, args...)
	}
	if o.code != 0 {
		return nil, gitTransferFailure(o, cwd, args, "GitVcsDriver.pullCurrentBranch.pull", "git pull failed")
	}
	status := "pulled"
	if before != "" && gitRead(ctx, cwd, "rev-parse", "HEAD") == before {
		status = "skipped_up_to_date"
	}
	return object{"status": status, "refName": branch, "upstreamRef": up}, nil
}
func (s *Server) autoPullEnabled(cwd string) bool {
	var id string
	if s.db.QueryRow("SELECT project_id FROM projection_projects WHERE deleted_at IS NULL AND workspace_root=? ORDER BY created_at,project_id LIMIT 1", cwd).Scan(&id) != nil {
		return false
	}
	settings, e := s.settings()
	if e != nil {
		return false
	}
	return projectAutoPull(settings, id)
}
func projectAutoPull(settings object, id string) bool {
	if entries, ok := settings["projectSettingsOverrides"].(object); ok {
		if entry, ok := entries[id].(object); ok {
			if v, ok := entry["defaultAutoPull"].(bool); ok {
				return v
			}
		}
	}
	return settings["defaultAutoPull"] == true
}
func (s *Server) waitForStatusFetch(ctx context.Context, cwd, common string) {
	branch := reviewHead(ctx, cwd)
	remote := gitRead(ctx, cwd, "config", "--get", "branch."+branch+".remote")
	p := &s.statusFetch
	p.mu.Lock()
	var done chan struct{}
	if f := p.entries[common+"\x00"+remote]; f != nil {
		done = f.done
	}
	p.mu.Unlock()
	if done != nil {
		select {
		case <-ctx.Done():
		case <-done:
		}
	}
}

func (s *Server) autoPullProjectsAtStartup() {
	ctx := s.ctx
	settings, err := s.settings()
	if err != nil {
		return
	}
	rows, err := s.db.QueryContext(ctx, "SELECT project_id,workspace_root FROM projection_projects WHERE deleted_at IS NULL ORDER BY created_at,project_id")
	if err != nil {
		return
	}
	seen := map[string]bool{}
	var roots []string
	for rows.Next() {
		var id, cwd string
		if err = rows.Scan(&id, &cwd); err != nil {
			break
		}
		if !seen[cwd] && projectAutoPull(settings, id) {
			seen[cwd] = true
			roots = append(roots, cwd)
		}
	}
	rowsErr := rows.Err()
	rows.Close()
	if err != nil || rowsErr != nil || len(roots) == 0 {
		return
	}
	var workers sync.WaitGroup
	jobs := make(chan string)
	for range min(4, len(roots)) {
		workers.Go(func() {
			for cwd := range jobs {
				if ctx.Err() != nil {
					return
				}
				s.autoPullStartupRoot(ctx, cwd)
			}
		})
	}
	for _, cwd := range roots {
		select {
		case <-ctx.Done():
			close(jobs)
			workers.Wait()
			return
		case jobs <- cwd:
		}
	}
	close(jobs)
	workers.Wait()
}

func (s *Server) autoPullStartupRoot(ctx context.Context, cwd string) {
	path := canonicalBranchPath(cwd)
	entry, release := s.statuses.acquire(path)
	defer release()
	entry.mu.Lock()
	defer entry.mu.Unlock()
	branch := reviewHead(ctx, path)
	if branch == "" {
		return
	}
	common := gitRead(ctx, path, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if s.fetchInterval() > 0 {
		s.fetchStatusUpstream(ctx, path, common, branch)
		s.waitForStatusFetch(ctx, path, common)
	}
	local, err := readGitLocal(ctx, path, false)
	if err != nil || local["refName"] != branch || local["isDefaultRef"] != true || local["hasWorkingTreeChanges"] != false {
		return
	}
	r := readGitRemote(ctx, path, local)
	if r == nil || r["hasUpstream"] != true || r["aheadCount"] != 0 || r["behindCount"].(int) <= 0 {
		return
	}
	if _, err = pullGit(ctx, path); err == nil {
		s.branches.slot(common).invalidated.Store(true)
		if len(entry.subs) > 0 {
			_, _ = entry.refresh(ctx, s, entry.wantsRemote(), true, false, false, cwd)
		}
	}
}
