package server

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"
)

func checkpointRef(scope string, ordinal int) string {
	digest := sha256.Sum256([]byte(scope))
	key := base64.RawURLEncoding.EncodeToString([]byte(hex.EncodeToString(digest[:16])))
	return "refs/t3/orchestration-v2/checkpoints/" + key + "/ordinal/" + strconv.Itoa(ordinal)
}

func checkpointID(scope string, n int) string {
	return "checkpoint:scope:" + launchIDPart(scope) + ":name:" + strconv.Itoa(n)
}

func checkpointRepository(ctx context.Context, cwd string) string {
	o := gitRun(ctx, cwd, 5*time.Second, "rev-parse", "--is-inside-work-tree")
	if o.code == 0 && strings.TrimSpace(o.stdout) == "true" {
		return "ready"
	}
	if o.code == 0 || strings.HasPrefix(o.stderr, "fatal: not a git repository") || strings.HasPrefix(o.stderr, "fatal: cannot use bare repository") || !folderExists(cwd) || o.code == -1 && ctx.Err() == nil && o.stderr == "" {
		return "missing"
	}
	return "error"
}

func checkpointRefStatus(ctx context.Context, cwd, ref string) string {
	o := gitRun(ctx, cwd, 5*time.Second, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	switch o.code {
	case 0:
		return "ready"
	case 1:
		return "missing"
	default:
		return "error"
	}
}

type checkpointGitError struct {
	code    int
	message string
}

func (e *checkpointGitError) Error() string { return e.message }

var checkpointSyncUnavailable = regexp.MustCompile(`(?im)(fsync error on [^\r\n]+: operation not supported|cannot update ref [^\r\n]+: couldn't write '[^\r\n]+\.lock')\r?$`)

func checkpointDurableArgs(args ...string) []string {
	config := []string{"-c", "core.fsync=objects,reference", "-c", "core.fsyncMethod=fsync"}
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		config = append(config, "-c", "core.fsyncMethod=batch")
	}
	return append(config, args...)
}

func checkpointAlternate(path string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(path); i++ {
		c := path[i]
		switch {
		case c == '"' || c == '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c < 32 || c >= 127:
			fmt.Fprintf(&b, "\\%03o", c)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func checkpointGit(ctx context.Context, cwd string, opt gitOptions, args ...string) (string, error) {
	opt.limit = 32 << 20
	opt.worktreeProcess = true
	o := gitExec(ctx, cwd, 30*time.Second, opt, args...)
	if runtime.GOOS == "darwin" && o.code > 0 && slices.Contains(args, "core.fsyncMethod=fsync") && checkpointSyncUnavailable.MatchString(o.stderr) {
		args = slices.Clone(args)
		for j, arg := range args {
			if arg == "core.fsyncMethod=fsync" || arg == "core.fsyncMethod=batch" {
				args[j] = "core.fsyncMethod=writeout-only"
			}
		}
		o = gitExec(ctx, cwd, 30*time.Second, opt, args...)
	}
	if o.code != 0 || o.outputClipped {
		return "", &checkpointGitError{o.code, fmt.Sprintf("git %s: %s (exit %d)", args[len(args)-1], strings.TrimSpace(o.stderr), o.code)}
	}
	return strings.TrimSuffix(o.stdout, "\n"), nil
}

// Publish immutable Git objects before the ref. Cancellation can leave unreachable
// objects for GC, but can never make a ref point into a deleted quarantine.
func publishCheckpointObjects(private, shared string) error {
	entries, err := os.ReadDir(private)
	if err != nil {
		return err
	}
	for _, bucket := range entries {
		name := bucket.Name()
		if name != "pack" {
			if len(name) != 2 {
				continue
			}
			if _, err := hex.DecodeString(name); err != nil {
				continue
			}
		}
		from, to := filepath.Join(private, name), filepath.Join(shared, name)
		files, err := os.ReadDir(from)
		if err != nil {
			return err
		}
		info, err := bucket.Info()
		if err != nil {
			return err
		}
		if err = os.MkdirAll(to, info.Mode().Perm()); err != nil {
			return err
		}
		for _, file := range files {
			src, dst := filepath.Join(from, file.Name()), filepath.Join(to, file.Name())
			if err = os.Link(src, dst); err != nil && !errors.Is(err, os.ErrExist) {
				if err = os.Rename(src, dst); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func checkpointIdentity() []string {
	return []string{"GIT_AUTHOR_NAME=T3 Code", "GIT_COMMITTER_NAME=T3 Code", "GIT_AUTHOR_EMAIL=t3code@users.noreply.github.com", "GIT_COMMITTER_EMAIL=t3code@users.noreply.github.com"}
}

func publishCheckpointRef(ctx context.Context, cwd, ref, oid string) error {
	_, err := checkpointGit(ctx, cwd, gitOptions{}, checkpointDurableArgs("update-ref", ref, oid)...)
	return err
}

func captureCheckpointRef(ctx context.Context, cwd, ref, previous string, exclusions []string) error {
	common, err := checkpointGit(ctx, cwd, gitOptions{}, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return err
	}
	shared := filepath.Join(common, "objects")
	private, err := os.MkdirTemp(shared, "tmp_objdir-t3-checkpoint-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(private)
	env := append(checkpointIdentity(), "GIT_INDEX_FILE="+filepath.Join(private, "index"), "GIT_OBJECT_DIRECTORY="+private, "GIT_QUARANTINE_PATH="+private, "GIT_ALTERNATE_OBJECT_DIRECTORIES="+checkpointAlternate(shared))
	index := checkpointIndex{ctx: ctx, cwd: cwd, opt: gitOptions{env: env}, config: checkpointDurableArgs(
		"-c", "lfs.storage="+filepath.Join(private, "lfs"),
		"-c", "core.fsmonitor=false", "-c", "sparse.expectFilesOutsideOfPatterns=false",
		"-c", "core.splitIndex=false", "-c", "splitIndex.sharedIndexExpire=never",
		"-c", "core.ignorestat=false", "-c", "core.safecrlf=false",
	)}
	run := func(args ...string) (string, error) { return index.git("", args...) }
	headResult := gitRun(ctx, cwd, 5*time.Second, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	if headResult.code != 0 && headResult.code != 1 {
		return fmt.Errorf("reading checkpoint HEAD: %s", headResult.stderr)
	}
	head := strings.TrimSpace(headResult.stdout)
	moves := checkpointHeadMoves(ctx, cwd)
	mark := moves.mark(head, 0)
	sparse := gitRead(ctx, cwd, "config", "--bool", "core.sparseCheckout") == "true"
	if err = index.readTree(head, filepath.Join(private, "index"), sparse); err != nil {
		return err
	}
	if err = index.stageWorkspace(sparse, exclusions); err != nil {
		return err
	}
	oid, err := run("write-tree")
	if err != nil {
		return err
	}
	args := []string{"commit-tree", oid}
	if head != "" {
		args = append(args, "-p", head)
	}
	if mark != "" && previous != "" {
		if second := index.afterBranchSwitch(moves, previous, ref); second != "" {
			args = append(args, "-p", second)
		}
	}
	args = append(args, "-m", "t3 checkpoint ref="+ref+mark)
	commit, err := run(args...)
	if err != nil {
		return err
	}
	if err = publishCheckpointLFS(ctx, cwd, common, private); err != nil {
		return err
	}
	if err = publishCheckpointObjects(private, shared); err != nil {
		return err
	}
	return publishCheckpointRef(ctx, cwd, ref, commit)
}

func checkpointNumstat(ctx context.Context, cwd, from, to string, exclusions []string, space bool) ([]reviewStat, error) {
	args := []string{"-c", "diff.relative=false", "diff", "--no-color", "--no-ext-diff", "--no-textconv", "--submodule=short", "--numstat", "-z", from + "^{commit}", to + "^{commit}"}
	if space {
		args = append(args, "--ignore-all-space")
	}
	if len(exclusions) > 0 {
		args = append(args, "--", ":(top)")
	}
	for _, rel := range exclusions {
		args = append(args, ":(exclude,literal)"+rel)
	}
	out, err := checkpointGit(ctx, cwd, gitOptions{}, args...)
	if err != nil {
		return nil, err
	}
	rows := parseReviewStats(out)
	order := collate.New(language.AmericanEnglish)
	slices.SortStableFunc(rows, func(a, b reviewStat) int { return order.CompareString(a.Path, b.Path) })
	return rows, nil
}

func authoredStats(rows []reviewStat, paths map[string]bool) []reviewStat {
	if paths == nil {
		return rows
	}
	return slices.DeleteFunc(rows, func(r reviewStat) bool { return !paths[r.Path] && (r.Previous == nil || !paths[*r.Previous]) })
}

func checkpointFileStats(ctx context.Context, cwd, from, to string, exclusions []string) ([]any, error) {
	files := []any{}
	from = checkpointTurnStart(ctx, cwd, from, to)
	rows, err := checkpointNumstat(ctx, cwd, from, to, exclusions, false)
	if err != nil {
		return files, err
	}
	if len(rows) > 0 {
		rows = authoredStats(rows, gitHistory{ctx, cwd}.authored(from, to))
	}
	for _, r := range rows {
		files = append(files, object{"path": r.Path, "kind": "modified", "additions": r.Add, "deletions": r.Del})
	}
	return files, nil
}
