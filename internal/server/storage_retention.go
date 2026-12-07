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
	"time"
)

type retentionState struct {
	mu     sync.Mutex
	wake   chan struct{}
	report *retentionPublication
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
		var before string
		for {
			state := s.storageRetentionFingerprint()
			if state != before {
				_, _ = s.runStorageRetention(s.ctx, "automatic")
				before = state
			}
			select {
			case <-s.ctx.Done():
				return
			case <-s.retention.wake:
			case <-timer.C:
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
		outcome, reason := s.cleanOneCheckout(ctx, row, projects, owners, rules, clock)
		entry["outcome"], entry["reason"] = outcome, reason
		entries = append(entries, entry)
	}
	return entries
}

func (s *Server) cleanOneCheckout(ctx context.Context, row retainedCheckout, projects []string, owners map[string]int, rules object, clock time.Time) (string, string) {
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
	reason := checkoutCleanupReason(ctx, row, rules, clock)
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
	args := []string{"status", "--porcelain", "--ignore-submodules=none", "--untracked-files=normal"}
	if rules["worktreeKeepWhen"] == "any-local-files" {
		args = append(args, "--ignored=matching")
	}
	// Retain untracked work for conservative modes and let Git recheck before removal.
	status := gitRun(ctx, path, 15*time.Second, args...)
	if status.code != 0 || status.outputClipped || strings.TrimSpace(status.stdout) != "" {
		return "kept", "Worktree has local changes or could not be inspected."
	}
	if err := removeGitWorktree(ctx, row.project, path, false); err != nil {
		return "failed", "Git could not remove the worktree."
	}
	return "removed", reason
}

func checkoutCleanupReason(ctx context.Context, row retainedCheckout, rules object, clock time.Time) string {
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
	if rules["worktreeOnMerge"] == true && checkoutHasMergedPullRequest(t) {
		defaultRef := gitRead(ctx, row.project, "symbolic-ref", "--quiet", "refs/remotes/origin/HEAD")
		if defaultRef != "" && gitRun(ctx, row.path, 10*time.Second, "merge-base", "--is-ancestor", "HEAD", defaultRef).code == 0 {
			return "Worktree branch was merged."
		}
	}
	if rules["worktreeUnchanged"] == true && (t["settledAt"] != nil || t["archivedAt"] != nil) {
		head := gitRead(ctx, row.path, "rev-parse", "HEAD")
		if head != "" && head == gitRead(ctx, row.project, "rev-parse", "HEAD") {
			return "Worktree has no commits beyond the project branch."
		}
	}
	return ""
}

func checkoutHasMergedPullRequest(thread object) bool {
	if slices.ContainsFunc(storedPullLinks(thread), func(v any) bool {
		return visiblePullLink(v) && asObject(asObject(v)["snapshot"])["state"] == "merged"
	}) {
		return true
	}
	return asObject(thread["linkedPullRequest"])["state"] == "merged" || asObject(thread["branchPullRequest"])["state"] == "merged"
}

func (s *Server) checkoutStillIdle(ctx context.Context, row retainedCheckout, path string) bool {
	id := rawString(row.thread, "id")
	var busy bool
	err := s.db.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM orchestration_v2_projection_runs WHERE thread_id=? AND status IN ('queued','starting','running','preparing','waiting')) OR
		EXISTS(SELECT 1 FROM orchestration_v2_projection_runtime_requests WHERE thread_id=? AND status='pending') OR
		EXISTS(SELECT 1 FROM orchestration_v2_projection_provider_sessions WHERE status NOT IN ('stopped','error','idle') AND json_extract(payload_json,'$.cwd')=?)`,
		id, id, path).Scan(&busy)
	if err != nil || busy {
		return false
	}
	thread, err := threadRow(s.db, id)
	if err != nil || thread["updatedAt"] != row.thread["updatedAt"] || thread["worktreePath"] != row.path {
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
