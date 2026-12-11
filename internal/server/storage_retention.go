package server

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type retentionState struct {
	mu             sync.Mutex
	wake           chan struct{}
	report         *retentionPublication
	retry          atomic.Bool
	liveWorkspaces sync.Map // Active turns keyed by pointer with their resolved working directories.
}

type retentionPublication struct {
	value   object
	changed chan struct{}
	next    *retentionPublication
}

var rotatedLogName = regexp.MustCompile(`\.(log|ndjson)\.[0-9]+$`)

func (s *Server) startStorageRetention() {
	s.retention.wake = make(chan struct{}, 1)
	s.retention.report = &retentionPublication{changed: make(chan struct{})}
	s.jobs.Go(func() {
		timer := time.NewTicker(time.Hour)
		defer timer.Stop()
		s.pruneDeviceProofs()
		var before string
		for {
			state := s.storageRetentionFingerprint()
			if s.retention.retry.Swap(false) || state != before {
				_, _ = s.runStorageRetention(s.ctx, "automatic")
				before = state
			}
			select {
			case <-s.ctx.Done():
				return
			case <-s.retention.wake:
			case <-timer.C:
				s.pruneDeviceProofs()
				before = ""
			}
		}
	})
}

func (s *Server) requestStorageRetention() {
	select {
	case s.retention.wake <- struct{}{}:
	default:
	}
}

func (s *Server) retryDeletedWorktreeRetention(thread string) {
	var deletedWorktree bool
	err := s.exportReaders.QueryRowContext(s.ctx, `SELECT EXISTS(
		SELECT 1 FROM orchestration_v2_projection_threads WHERE thread_id=? AND deleted_at IS NOT NULL
		AND json_type(payload_json,'$.worktreePath')='text')`, thread).Scan(&deletedWorktree)
	if err == nil && deletedWorktree {
		s.retention.retry.Store(true)
		s.requestStorageRetention()
	}
}

func (s *Server) storageRetentionFingerprint() string {
	settings, err := s.runtimeSettings()
	if err != nil {
		return ""
	}
	projects := object{}
	for id, value := range asObject(settings[projectOverrides]) {
		if cleanup, ok := asObject(value)["worktreeCleanup"]; ok {
			projects[id] = cleanup
		}
	}
	var deletes string
	_ = s.db.QueryRow("SELECT coalesce(max(deleted_at),'') FROM orchestration_v2_projection_threads").Scan(&deletes)
	return jsonValue([]any{settings["storageCleanup"], settings["worktreeCleanup"], projects, deletes})
}

func cleanupEntry(kind, status, reason string) object {
	return object{"kind": kind, "outcome": status, "reason": reason, "path": nil,
		"projectPath": nil, "threadId": nil, "threadTitle": nil, "bytes": nil, "files": nil}
}

func (s *Server) runStorageRetention(ctx context.Context, trigger string) (object, error) {
	s.retention.mu.Lock()
	defer s.retention.mu.Unlock()
	settings, err := s.runtimeSettings()
	if err != nil {
		return nil, err
	}
	started := time.Now()
	entries := s.cleanRetainedWorktrees(ctx, settings, started)
	for _, group := range []struct{ key, dir, kind, label string }{
		{"browserArtifactsAfterDays", "browser-artifacts", "browser-artifacts", "browser artifacts"},
		{"logsAfterDays", "logs", "logs", "rotated logs"},
	} {
		days, ok := asObject(settings["storageCleanup"])[group.key].(float64)
		if !ok || !safeInteger(days) || days < 1 || days > 3650 {
			continue
		}
		enabled := func() bool {
			current, err := s.runtimeSettings()
			return err == nil && asObject(current["storageCleanup"])[group.key] == days
		}
		files, bytes, err := cleanRetentionFiles(ctx, filepath.Join(s.dir, group.dir), started.AddDate(0, 0, -int(days)), group.kind == "logs", enabled)
		entry := cleanupEntry(group.kind, "kept", "No expired files")
		if files > 0 {
			entry["outcome"], entry["reason"] = "removed", fmt.Sprintf("Removed %d %s", files, group.label)
			entry["files"], entry["bytes"] = files, bytes
		}
		if err != nil {
			entry["outcome"], entry["reason"] = "failed", err.Error()
		}
		entries = append(entries, entry)
	}
	counts := map[string]int{"removed": 0, "kept": 0, "failed": 0}
	var freed int64
	for _, entry := range entries {
		counts[rawString(entry, "outcome")]++
		if bytes, ok := entry["bytes"].(int64); ok {
			freed += bytes
		}
	}
	order := map[string]int{"failed": 0, "removed": 1, "kept": 2}
	slices.SortStableFunc(entries, func(a, b object) int { return order[rawString(a, "outcome")] - order[rawString(b, "outcome")] })
	const limit = 100
	report := object{"trigger": trigger, "startedAt": iso(started), "finishedAt": now(),
		"entries": entries[:min(limit, len(entries))], "counts": counts, "bytesFreed": freed, "omittedCount": max(0, len(entries)-limit)}
	next := &retentionPublication{value: report, changed: make(chan struct{})}
	s.retention.report.next = next
	close(s.retention.report.changed)
	s.retention.report = next
	return report, nil
}

func (c *socket) streamRetention(ctx context.Context, f rpcFrame, acks <-chan struct{}) {
	if !c.allowed(f.ID, "orchestration:read") {
		return
	}
	c.retention.mu.Lock()
	entry := c.retention.report
	c.retention.mu.Unlock()
	var window chunkWindow
	for window.acquire(ctx, acks) {
		if c.write(object{"_tag": "Chunk", "requestId": f.ID, "values": []object{entry.value}}) != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-entry.changed:
			entry = entry.next
		}
	}
}

func cleanRetentionFiles(ctx context.Context, path string, before time.Time, rotated bool, enabled func() bool) (int64, int64, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) || err == nil && !info.IsDir() {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return 0, 0, err
	}
	defer root.Close()
	if opened, err := root.Stat("."); err != nil || !os.SameFile(info, opened) {
		return 0, 0, nil
	}
	var files, bytes int64
	err = fs.WalkDir(root.FS(), ".", func(rel string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil || ctx.Err() != nil {
			return errors.Join(err, ctx.Err())
		}
		if d.IsDir() {
			if rel != "." && !rotated {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || rotated && !rotatedLogName.MatchString(d.Name()) {
			return nil
		}
		state, err := root.Lstat(rel)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if !state.Mode().IsRegular() || !state.ModTime().Before(before) {
			return nil
		}
		if !enabled() {
			return fs.SkipAll
		}
		if err = root.Remove(rel); os.IsNotExist(err) {
			return nil
		} else if err != nil {
			return err
		}
		files++
		bytes += state.Size()
		return nil
	})
	return files, bytes, err
}

type retainedCheckout struct {
	thread        object
	path, project string
}

func worktreeRetentionRules(settings object, project string) object {
	entry := asObject(asObject(settings[projectOverrides])[project])
	for _, item := range []any{entry["worktreeCleanup"], settings["worktreeCleanup"]} {
		switch rawString(asObject(item), "mode") {
		case "off":
			return nil
		case "custom":
			return asObject(asObject(item)["rules"])
		}
	}
	return asObject(settings["storageCleanup"])
}

func worktreeRetentionEnabled(rules object) bool {
	return rules["worktreeAfterDays"] != nil || rules["worktreeSettledAfterDays"] != nil ||
		rules["worktreeOnDelete"] == true || rules["worktreeOnMerge"] == true || rules["worktreeUnchanged"] == true
}

func (s *Server) retainedCheckouts(ctx context.Context) ([]retainedCheckout, []string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT t.payload_json,coalesce(p.workspace_root,'')
		FROM orchestration_v2_projection_threads t LEFT JOIN projection_projects p ON t.project_id=p.project_id
		WHERE json_type(t.payload_json,'$.worktreePath')='text' ORDER BY t.thread_id`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var list []retainedCheckout
	for rows.Next() {
		var raw []byte
		var root string
		if err := rows.Scan(&raw, &root); err != nil {
			return nil, nil, err
		}
		thread := asObject(decodeStoredJSON("OrchestrationV2AppThreadJson", raw))
		path := rawString(thread, "worktreePath")
		if filepath.IsAbs(path) {
			list = append(list, retainedCheckout{thread, path, root})
		}
	}
	if err = rows.Err(); err != nil {
		return nil, nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, nil, err
	}
	roots, err := s.db.QueryContext(ctx, "SELECT workspace_root FROM projection_projects WHERE deleted_at IS NULL")
	if err != nil {
		return nil, nil, err
	}
	defer roots.Close()
	var projects []string
	for roots.Next() {
		var path string
		if err = roots.Scan(&path); err != nil {
			return nil, nil, err
		}
		projects = append(projects, workspaceRoot(path))
	}
	return list, projects, roots.Err()
}

func (s *Server) cleanRetainedWorktrees(ctx context.Context, settings object, clock time.Time) []object {
	entries := []object{}
	enabled := worktreeRetentionEnabled(worktreeRetentionRules(settings, ""))
	for id := range asObject(settings[projectOverrides]) {
		enabled = enabled || worktreeRetentionEnabled(worktreeRetentionRules(settings, id))
	}
	if !enabled {
		return entries
	}
	list, projects, err := s.retainedCheckouts(ctx)
	if err != nil {
		return append(entries, cleanupEntry("worktree", "failed", err.Error()))
	}
	owners := map[string]int{}
	for _, row := range list {
		if row.thread["deletedAt"] == nil {
			owners[realOrClean(row.path)]++
		}
	}
	mergeBases := map[string]retainedMergeBase{}
	for _, row := range list {
		if ctx.Err() != nil {
			break
		}
		rules := worktreeRetentionRules(settings, rawString(row.thread, "projectId"))
		if !worktreeRetentionEnabled(rules) || !folderExists(row.path) {
			continue
		}
		entry := cleanupEntry("worktree", "kept", "")
		entry["path"], entry["projectPath"], entry["threadId"], entry["threadTitle"] = row.path, row.project, row.thread["id"], row.thread["title"]
		outcome, reason := s.cleanOneCheckout(ctx, row, projects, owners, rules, clock, mergeBases)
		entry["outcome"], entry["reason"] = outcome, reason
		entries = append(entries, entry)
	}
	return entries
}

func (s *Server) cleanOneCheckout(ctx context.Context, row retainedCheckout, projects []string, owners map[string]int, rules object, clock time.Time, mergeBases map[string]retainedMergeBase) (string, string) {
	t, path := row.thread, workspaceRoot(row.path)
	id, branch := rawString(t, "id"), rawString(t, "branch")
	if path == "" || row.project == "" || branch == "" {
		return "kept", "Project, worktree or branch is unavailable."
	}
	limit := 1
	deleted := t["deletedAt"] != nil
	if deleted {
		limit = 0
	}
	if owners[path] > limit {
		return "kept", "Worktree is shared by another thread."
	}
	for _, project := range projects {
		if project != "" && inDirectory(path, project) {
			return "kept", "Contains a project checkout."
		}
	}
	release, err := s.worktreeLeases.acquire(ctx, reservationPath(row.path))
	if err != nil {
		return "kept", "Worktree cleanup was canceled."
	}
	defer release()
	info, err := os.Lstat(row.path)
	if err != nil || !info.IsDir() || gitRead(ctx, path, "symbolic-ref", "--short", "HEAD") != branch {
		return "kept", "Worktree or branch changed."
	}
	if task, err := s.findTask(path); err != nil || task != nil {
		return "kept", "Task folder requires constituent checkout cleanup."
	}
	head := gitRead(ctx, path, "rev-parse", "HEAD")
	reason := s.checkoutCleanupReason(ctx, row, rules, clock, head, mergeBases)
	if reason == "" {
		return "kept", "No rules apply."
	}
	queue := s.lockQueue(id)
	defer queue.Unlock()
	if !s.checkoutStillIdle(ctx, row, path) {
		return "kept", "Thread, provider or terminal is active."
	}
	current, err := s.runtimeSettings()
	if err != nil || !reflect.DeepEqual(worktreeRetentionRules(current, rawString(t, "projectId")), rules) {
		return "kept", "Settings changed during cleanup."
	}
	if !managedRetentionRoot(s.Base, current, path) {
		return "kept", "Outside the managed worktree folder."
	}
	if !registeredWorktree(row.project, path) || equalExistingPath(row.project, path) {
		return "kept", "Worktree registration changed."
	}
	trackedOnly := rules["worktreeKeepWhen"] == "tracked-changes"
	untracked := "--untracked-files=normal"
	if trackedOnly {
		untracked = "--untracked-files=no"
	}
	args := []string{"status", "--porcelain", "--ignore-submodules=none", untracked}
	if rules["worktreeKeepWhen"] == "any-local-files" {
		args = append(args, "--ignored=matching")
	}
	status := gitRun(ctx, path, 15*time.Second, args...)
	if status.code != 0 || status.outputClipped || strings.TrimSpace(status.stdout) != "" {
		return "kept", "Worktree has local changes or could not be inspected."
	}
	if gitRead(ctx, path, "rev-parse", "HEAD") != head || gitRead(ctx, path, "symbolic-ref", "--short", "HEAD") != branch {
		return "kept", "Worktree or branch changed."
	}
	shared, err := s.retainedCheckoutShared(ctx, path, id)
	if err != nil {
		return "kept", "Worktree ownership could not be verified."
	}
	if shared {
		return "kept", "Worktree is shared by another thread."
	}
	if retentionHasHiddenTrackedChanges(ctx, path) {
		return "kept", "Worktree has hidden tracked changes or they could not be inspected."
	}
	if trackedOnly {
		admin := gitRead(ctx, path, "rev-parse", "--absolute-git-dir")
		if admin == "" {
			return "kept", "Worktree registration changed."
		}
		if _, err := os.Lstat(filepath.Join(admin, "locked")); !errors.Is(err, os.ErrNotExist) {
			return "kept", "Worktree is locked or its lock could not be inspected."
		}
		// Remove untracked files before Git's non-forced removal rechecks normal status.
		if gitRun(ctx, path, 30*time.Second, "clean", "-ffdx").code != 0 {
			return "failed", "Git could not clean untracked worktree files."
		}
	}
	if err := removeGitWorktree(ctx, row.project, path, false); err != nil {
		return "failed", "Git could not remove the worktree."
	}
	return "removed", reason
}

func retentionHasHiddenTrackedChanges(ctx context.Context, cwd string) bool {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	index := gitRun(ctx, cwd, 15*time.Second, "ls-files", "--stage", "-v", "-z")
	if index.code != 0 || index.outputClipped {
		return true
	}
	for row := range strings.SplitSeq(index.stdout, "\x00") {
		if row == "" || !(row[0] == 'S' || row[0] >= 'a' && row[0] <= 'z') {
			continue
		}
		header, path, _ := strings.Cut(row, "\t")
		fields := strings.Fields(header)
		if len(fields) != 4 || !filepath.IsLocal(path) {
			return true
		}
		mode, expected := fields[1], fields[2]
		if mode == "160000" {
			continue
		}
		full := filepath.Join(cwd, path)
		file, err := os.Lstat(full)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return true
		}
		var hash gitOutput
		switch {
		case file.Mode()&os.ModeSymlink != 0 && mode == "120000":
			target, err := os.Readlink(full)
			if err != nil {
				return true
			}
			hash = gitExec(ctx, cwd, 5*time.Second, gitOptions{stdin: target}, "hash-object", "--stdin")
		case file.Mode().IsRegular() && mode == "120000":
			hash = gitRun(ctx, cwd, 5*time.Second, "hash-object", "--no-filters", "--", path)
		case file.Mode().IsRegular():
			hash = gitRun(ctx, cwd, 5*time.Second, "hash-object", "--", path)
		default:
			return true
		}
		if hash.code != 0 || strings.TrimSpace(hash.stdout) != expected {
			return true
		}
	}
	return ctx.Err() != nil
}

func (s *Server) retainedCheckoutShared(ctx context.Context, path, owner string) (bool, error) {
	rows, err := s.exportReaders.QueryContext(ctx, `SELECT json_extract(payload_json,'$.worktreePath')
		FROM orchestration_v2_projection_threads WHERE deleted_at IS NULL AND thread_id!=?
		AND json_type(payload_json,'$.worktreePath')='text'`, owner)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var other string
		if err := rows.Scan(&other); err != nil {
			return false, err
		}
		if filepath.IsAbs(other) {
			if rel, err := filepath.Rel(path, realOrClean(other)); err == nil && rel == "." {
				return true, nil
			}
		}
	}
	return false, rows.Err()
}

func (s *Server) checkoutCleanupReason(ctx context.Context, row retainedCheckout, rules object, clock time.Time, head string, mergeBases map[string]retainedMergeBase) string {
	t := row.thread
	if t["deletedAt"] != nil {
		if rules["worktreeOnDelete"] == true {
			return "Thread was deleted."
		}
		return ""
	}
	last := max(settlementDate(t, "updatedAt"), settlementDate(t, "latestUserMessageAt"))
	if days, ok := rules["worktreeAfterDays"].(float64); ok && last > 0 && float64(clock.UnixMilli()-last) > days*86400000 {
		return "Worktree exceeded its inactivity retention."
	}
	if days, ok := rules["worktreeSettledAfterDays"].(float64); ok && t["settledAt"] != nil {
		since := max(last, settlementDate(t, "settledAt"))
		if float64(clock.UnixMilli()-since) >= max(float64(time.Minute.Milliseconds()), days*86400000) {
			return "Worktree exceeded its settled retention."
		}
	}
	if rules["worktreeOnMerge"] == true && head != "" && s.checkoutMerged(ctx, row, head, mergeBases) {
		return "Worktree branch was merged."
	}
	if rules["worktreeUnchanged"] == true && (t["settledAt"] != nil || t["archivedAt"] != nil) {
		if head != "" && head == gitRead(ctx, row.project, "rev-parse", "HEAD") {
			return "Worktree has no commits beyond the project branch."
		}
	}
	return ""
}

type retainedMergeBase struct {
	branch, commit, remoteURL string
}

func readRetainedMergeBase(ctx context.Context, project string) retainedMergeBase {
	remotes := strings.Fields(gitRead(ctx, project, "remote"))
	if len(remotes) == 0 {
		return retainedMergeBase{}
	}
	remote := remotes[0]
	if slices.Contains(remotes, "origin") {
		remote = "origin"
	}
	prefix := "refs/remotes/" + remote + "/"
	ref := gitRead(ctx, project, "symbolic-ref", "--quiet", prefix+"HEAD")
	branch, ok := strings.CutPrefix(ref, prefix)
	opts := gitOptions{env: gitFetchEnvironment}
	if !ok {
		reply := gitExec(ctx, project, 20*time.Second, opts, "ls-remote", "--symref", "--", remote, "HEAD")
		for line := range strings.SplitSeq(reply.stdout, "\n") {
			if name, found := strings.CutPrefix(line, "ref: refs/heads/"); found {
				if value, found := strings.CutSuffix(name, "\tHEAD"); found {
					branch = value
					break
				}
			}
		}
	}
	if branch == "" || gitRun(ctx, project, 5*time.Second, "check-ref-format", "refs/heads/"+branch).code != 0 {
		return retainedMergeBase{}
	}
	ref = prefix + branch
	fetched := gitExec(ctx, project, 20*time.Second, opts, "fetch", "--no-tags", "--", remote, "+refs/heads/"+branch+":"+ref)
	if fetched.code != 0 {
		return retainedMergeBase{}
	}
	return retainedMergeBase{branch, gitRead(ctx, project, "rev-parse", "--verify", ref), gitRead(ctx, project, "remote", "get-url", remote)}
}

func (s *Server) checkoutMerged(ctx context.Context, row retainedCheckout, head string, bases map[string]retainedMergeBase) bool {
	base, ok := bases[row.project]
	if !ok {
		base = readRetainedMergeBase(ctx, row.project)
		bases[row.project] = base
	}
	if base.commit == "" {
		return false
	}
	branch := rawString(row.thread, "branch")
	if branch == base.branch {
		return false
	}
	repo, ok := githubRemote(base.remoteURL)
	if !ok {
		return false
	}
	token, err := s.githubToken(ctx, repo.host)
	if err != nil {
		return false
	}
	pulls, err := s.githubListPRs(ctx, repo, token, branch, "all", 10, false)
	if err != nil || len(pulls) == 0 || slices.ContainsFunc(pulls, func(pr *forgePull) bool {
		return pr.summary["state"] == "open"
	}) {
		return false
	}
	pr := pulls[0]
	if pr.summary["state"] != "merged" {
		return false
	}
	integrated := gitRun(ctx, row.path, 10*time.Second, "merge-base", "--is-ancestor", head, base.commit).code == 0
	return integrated || pr.summary["headBranch"] == branch && pr.summary["baseBranch"] == base.branch && pr.sha == head
}

func (s *Server) checkoutStillIdle(ctx context.Context, row retainedCheckout, path string) bool {
	id := rawString(row.thread, "id")
	var busy bool
	err := s.db.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM orchestration_v2_projection_runs WHERE thread_id=? AND status IN ('queued','starting','running','preparing','waiting')) OR
		EXISTS(SELECT 1 FROM orchestration_v2_projection_runtime_requests WHERE thread_id=? AND status='pending') OR
		(? AND EXISTS(SELECT 1 FROM orchestration_v2_effect_outbox WHERE thread_id=? AND status NOT IN ('succeeded','cancelled'))) OR
		EXISTS(SELECT 1 FROM orchestration_v2_projection_provider_sessions p
			JOIN orchestration_v2_projection_provider_session_bindings b ON b.provider_session_id=p.provider_session_id
			WHERE p.status NOT IN ('stopped','error','idle') AND json_extract(p.payload_json,'$.cwd')=?)`,
		id, id, row.thread["deletedAt"] != nil, id, path).Scan(&busy)
	if err != nil || busy {
		return false
	}
	thread, err := threadRow(s.db, id)
	if err != nil || thread["updatedAt"] != row.thread["updatedAt"] || thread["worktreePath"] != row.path {
		return false
	}
	// Deletion cancels the projections before the provider returns.
	s.retention.liveWorkspaces.Range(func(_, cwd any) bool {
		busy = inDirectory(path, cwd.(string))
		return !busy
	})
	if busy {
		return false
	}
	s.terminals.mu.Lock()
	defer s.terminals.mu.Unlock()
	for _, term := range s.terminals.sessions {
		if term.process != nil && inDirectory(path, realOrClean(term.cwd)) {
			return false
		}
	}
	return true
}

func managedRetentionRoot(base string, settings object, path string) bool {
	roots := []any{filepath.Join(base, "worktrees"), settings["worktreesDirectory"]}
	roots = append(roots, arrayField(settings, "previousWorktreesDirectories")...)
	for _, input := range roots {
		dir, _ := input.(string)
		dir = expandHome(dir)
		if !filepath.IsAbs(dir) {
			continue
		}
		root := workspaceRoot(dir)
		if root != "" && root != path && inDirectory(root, path) {
			return true
		}
	}
	return false
}
