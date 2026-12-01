package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

const gitIndexLocked = "Git's index is locked. Wait for other Git operations to finish, then try again."

func repositoryRewindTarget(records []object, ordinal int) object {
	var first object
	for _, p := range records {
		n := int(queueNumber(p, "ordinalWithinScope"))
		if p["status"] == "ready" && n >= ordinal && (first == nil || n < int(queueNumber(first, "ordinalWithinScope"))) {
			first = p
		}
	}
	if first == nil {
		return nil
	}
	end := int(queueNumber(first, "ordinalWithinScope"))
	if end != ordinal && first["runId"] != nil {
		return nil
	}
	for _, p := range records {
		n := int(queueNumber(p, "ordinalWithinScope"))
		if ordinal < n && n < end && p["runId"] != nil && (p["status"] == "error" || p["status"] == "missing") {
			return nil
		}
	}
	return first
}

type restoreFolder struct {
	captureScope
	ref string
}

func (s *Server) restoreFolders(r *conversationRewind) (targets []restoreFolder, left []string, err error) {
	p := r.point
	scopes := []captureScope{{record: p.scope}}
	if p.task != nil {
		scopes = s.captureScopes(p.scope, rawString(r.thread, "projectId"), rawString(r.thread, "worktreePath"), false)
		// All repositories in the recorded task layout must have been resolved.
		for _, v := range arrayField(p.task, "repositories") {
			found := false
			for _, sc := range scopes[1:] {
				if sc.record["repositoryPath"] == asObject(v)["repositoryPath"] {
					found = true
					break
				}
			}
			if !found {
				return nil, nil, errors.New("The thread's repositories could not be read.")
			}
		}
	}
	if p.checkpoint["status"] == "ready" {
		targets = append(targets, restoreFolder{scopes[0], rawString(p.checkpoint, "ref")})
	}
	if len(scopes) > 1 {
		records, err := storedObjects(s.exportReaders, "OrchestrationV2CheckpointJson", `SELECT payload_json FROM orchestration_v2_projection_checkpoints WHERE thread_id=? ORDER BY ordinal_within_scope`, r.thread["id"])
		if err != nil {
			return nil, nil, err
		}
		groups := groupRecords(records, "scopeId")
		for _, scope := range scopes[1:] {
			rows := groups[rawString(scope.record, "id")]
			if chosen := repositoryRewindTarget(rows, p.ordinal); chosen != nil {
				targets = append(targets, restoreFolder{scope, rawString(chosen, "ref")})
				continue
			}
			for _, cp := range rows {
				if int(queueNumber(cp, "ordinalWithinScope")) > p.ordinal && (cp["status"] == "ready" || cp["runId"] != nil) {
					label := rawString(scope.record, "label")
					if label == "" {
						label = filepath.Base(rawString(scope.record, "cwd"))
					}
					left = append(left, label)
					break
				}
			}
		}
	}
	if len(targets) == 0 {
		return nil, nil, errors.New("no restorable checkpoint")
	}
	return targets, left, nil
}

func (f restoreFolder) backupRef() string {
	return strings.TrimSuffix(checkpointRef(rawString(f.record, "id"), 0), "ordinal/0") + "pre-rewind"
}

func restoreGitFiles(ctx context.Context, f restoreFolder, ref string) error {
	cwd := rawString(f.record, "cwd")
	opts := gitOptions{env: []string{"LC_ALL=C"}}
	oid, err := checkpointGit(ctx, cwd, opts, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	if err != nil {
		return err
	}
	scope := []string{"--", "."}
	for _, p := range f.exclude {
		scope = append(scope, ":(exclude,literal)"+p)
	}
	git := func(args ...string) (string, error) {
		if runtime.GOOS == "windows" {
			args = append([]string{"-c", "core.longpaths=true"}, args...)
		}
		return checkpointGit(ctx, cwd, opts, append(args, scope...)...)
	}
	tracked, err := git("ls-files", "--cached", "--with-tree="+oid, "-z")
	if err != nil {
		return err
	}
	reset := func(ctx context.Context) error {
		if err := os.MkdirAll(cwd, 0755); err != nil {
			return err
		}
		_, err := checkpointGit(ctx, cwd, opts, append([]string{"reset", "--quiet"}, scope...)...)
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	defer func() {
		if ctx.Err() != nil {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			_ = reset(cleanup)
		}
	}()
	if tracked != "" {
		sparse := gitRead(ctx, cwd, "config", "--bool", "core.sparseCheckout") == "true"
		args := []string{"restore", "--source", oid, "--worktree", "--staged"}
		if !sparse {
			args = append(args, "--ignore-skip-worktree-bits")
		}
		if _, err = git(args...); err != nil {
			return err
		}
		if sparse {
			rows, listErr := git("ls-files", "--full-name", "--sparse", "-v", "-z")
			var skipped strings.Builder
			if listErr == nil {
				for row := range strings.SplitSeq(rows, "\x00") {
					if len(row) > 2 && (row[:2] == "S " || row[:2] == "s ") && !strings.HasSuffix(row, "/") && utf8.ValidString(row) {
						skipped.WriteString(row[2:])
						skipped.WriteByte(0)
					}
				}
			}
			if skipped.Len() > 0 {
				kept, err := checkpointGit(ctx, cwd, gitOptions{stdin: skipped.String()}, "sparse-checkout", "check-rules", "-z")
				if err == nil && kept != "" {
					var paths strings.Builder
					for p := range strings.SplitSeq(kept, "\x00") {
						if p != "" {
							paths.WriteString(":(top,literal)" + p)
							paths.WriteByte(0)
						}
					}
					if _, err = checkpointGit(ctx, cwd, gitOptions{stdin: paths.String()}, "restore", "--source", oid, "--worktree", "--staged", "--ignore-skip-worktree-bits", "--pathspec-from-file=-", "--pathspec-file-nul"); err != nil {
						return err
					}
				}
			}
		}
	}
	for pass := 0; pass < 4; pass++ {
		if err = os.MkdirAll(cwd, 0755); err != nil {
			return err
		}
		out, err := git("clean", "-fd")
		if err != nil {
			files, readErr := os.ReadDir(cwd)
			if readErr == nil && len(files) == 0 && strings.Contains(err.Error(), "warning: failed to remove ./:") {
				break
			}
			_ = reset(ctx)
			return err
		}
		if !strings.HasPrefix(out, "Removing ") && !strings.Contains(out, "\nRemoving ") {
			break
		}
		if pass == 3 {
			if err = os.MkdirAll(cwd, 0755); err != nil {
				return err
			}
			remaining, err := git("clean", "-dn")
			if err != nil {
				return err
			}
			if strings.Contains(remaining, "Would remove ") {
				_ = reset(ctx)
				return errors.New("Could not clean the checkpoint workspace: untracked files remain.")
			}
		}
	}
	return reset(ctx)
}
func (s *Server) restoreRewind(ctx context.Context, targets []restoreFolder) error {
	for _, f := range targets {
		if checkpointRefStatus(ctx, rawString(f.record, "cwd"), f.ref) != "ready" {
			return errors.New("Checkpoint ref is unavailable.")
		}
	}
	var backups []restoreFolder
	var failure error
	for _, f := range targets {
		cwd := rawString(f.record, "cwd")
		s.captureLocks.with(ctx, realOrClean(cwd), func() {
			ref := f.backupRef()
			if checkpointRefStatus(ctx, cwd, ref) != "ready" {
				if failure = captureCheckpointRef(ctx, cwd, ref, "", f.exclude); failure != nil {
					return
				}
			}
			backups = append(backups, f)
			s.checkpointStates.Delete(rawString(f.record, "id"))
			failure = restoreGitFiles(ctx, f, f.ref)
		})
		if failure == nil {
			failure = ctx.Err()
		}
		if failure != nil {
			break
		}
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	for _, f := range slices.Backward(backups) {
		cwd := rawString(f.record, "cwd")
		s.captureLocks.with(cleanup, realOrClean(cwd), func() {
			if failure != nil {
				if err := restoreGitFiles(cleanup, f, f.backupRef()); err != nil {
					fmt.Fprintln(os.Stderr, "could not restore pre-rewind snapshot", f.backupRef(), err)
					return
				}
			}
			_, _ = checkpointGit(cleanup, cwd, gitOptions{}, "update-ref", "-d", f.backupRef())
		})
	}
	return failure
}

func addUnrestored(tx *sql.Tx, thread, request, ts string, left []string) error {
	if len(left) == 0 {
		return nil
	}
	t, err := rollbackRow(tx, "OrchestrationV2AppThreadJson", "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id=?", thread)
	if t == nil || err != nil {
		return err
	}
	t["rollbackUnrestored"], t["updatedAt"] = object{"requestId": request, "repositories": left}, ts
	return storeSystemThreadChange(tx, thread, threadChange{"thread.metadata-updated", ts, t, changeMeta(nil, nil, t["providerInstanceId"], nil), t})
}
