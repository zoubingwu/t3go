package server

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var checkpointLFSPath = regexp.MustCompile("^[0-9a-f]{2}/[0-9a-f]{2}/[0-9a-f]{64}$")

func publishCheckpointLFS(ctx context.Context, cwd, common, private string) error {
	source := filepath.Join(private, "lfs", "objects")
	storage := ""
	return filepath.WalkDir(source, func(path string, entry fs.DirEntry, err error) error {
		if path == source && errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		if !entry.Type().IsRegular() || !checkpointLFSPath.MatchString(filepath.ToSlash(rel)) {
			return nil
		}
		if storage == "" {
			cfg := gitRun(ctx, cwd, 5*time.Second, "config", "--null", "--get", "lfs.storage")
			if cfg.code != 0 && cfg.code != 1 {
				return fmt.Errorf("reading lfs.storage: %s", cfg.stderr)
			}
			value := strings.TrimSuffix(cfg.stdout, "\x00")
			if value == "" {
				value = "lfs"
			}
			storage = resolveFrom(common, value)
		}
		dst := filepath.Join(storage, "objects", rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0777); err != nil {
			return err
		}
		if err := os.Link(path, dst); err == nil || errors.Is(err, os.ErrExist) {
			return nil
		}
		// A custom LFS store can be on a different volume. Publish a complete copy.
		src, err := os.Open(path)
		if err != nil {
			return err
		}
		defer src.Close()
		temp := dst + "." + filepath.Base(private)
		if err = copyExclusive(src, temp); err != nil {
			return err
		}
		defer os.Remove(temp)
		err = os.Rename(temp, dst)
		if err != nil {
			if _, e := os.Stat(dst); e == nil {
				return nil
			}
		}
		return err
	})
}

type checkpointIndex struct {
	ctx    context.Context
	cwd    string
	opt    gitOptions
	config []string
}

func (i checkpointIndex) git(stdin string, args ...string) (string, error) {
	opt := i.opt
	opt.stdin = stdin
	return checkpointGit(i.ctx, i.cwd, opt, append(append([]string(nil), i.config...), args...)...)
}

func (i checkpointIndex) readTree(head, index string, sparse bool) error {
	if head == "" {
		_, err := i.git("", "read-tree", "--empty")
		return err
	}
	if !sparse {
		_, err := i.git("", "read-tree", head)
		return err
	}
	// Start with the real index's sparse bits. Reset staged contents to HEAD
	// before reading the working tree into the private index.
	source := gitRead(i.ctx, i.cwd, "rev-parse", "--path-format=absolute", "--git-path", "index")
	if src, err := os.Open(source); err == nil {
		stat, err := src.Stat()
		if err == nil {
			err = copyExclusive(src, index)
		}
		src.Close()
		if err == nil {
			// An index rewritten now could hide a same-size change with a racy timestamp.
			stamp := time.Unix(stat.ModTime().Add(-time.Millisecond).Unix(), 0)
			if _, err = i.git("", "read-tree", "--reset", head); err == nil && os.Chtimes(index, stamp, stamp) == nil && i.clearSparseFlags() == nil && os.Chtimes(index, stamp, stamp) == nil {
				return nil
			}
		}
		if err = os.Remove(index); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if gitRead(i.ctx, i.cwd, "config", "--bool", "core.sparseCheckoutCone") != "true" {
		return errors.New("cannot rebuild a checkpoint index for non-cone sparse checkout")
	}
	_, err := i.git("", "-c", "index.sparse=true", "read-tree", "--reset", head)
	return err
}

func (i checkpointIndex) clearSparseFlags() error {
	out, err := i.git("", "ls-files", "--full-name", "--sparse", "--stage", "-v", "-z")
	if err != nil {
		return err
	}
	var flagged, skipped []string
	var paths strings.Builder
	for row := range strings.SplitSeq(out, "\x00") {
		if len(row) < 3 {
			continue
		}
		switch {
		case row[0] == 's':
			return errors.New("combined sparse index flags require a fresh index")
		case row[0] >= 'a' && row[0] <= 'z':
			flagged = append(flagged, row[2:])
		case row[0] == 'S' && !strings.HasSuffix(row, "/"):
			_, path, _ := strings.Cut(row, "\t")
			skipped = append(skipped, row[2:])
			paths.WriteString(path)
			paths.WriteByte(0)
		}
	}
	if len(skipped) > 0 {
		selected, err := i.git(paths.String(), "sparse-checkout", "check-rules", "-z")
		if err != nil {
			return err
		}
		paths := map[string]bool{}
		for p := range strings.SplitSeq(selected, "\x00") {
			paths[p] = true
		}
		for _, row := range skipped {
			if _, p, _ := strings.Cut(row, "\t"); paths[p] {
				flagged = append(flagged, row)
			}
		}
	}
	if len(flagged) > 0 {
		_, err = i.git(strings.Join(flagged, "\x00")+"\x00", "update-index", "-z", "--index-info")
	}
	return err
}

var errIgnoredCheckpoint = errors.New("the workspace directory is ignored by its Git repository")
var stagedAddition = regexp.MustCompile("(?m)^:000000 ([0-7]{6}) 0+ ([0-9a-f]+) A\t")

func (i checkpointIndex) seedIgnoredWorkspace() error {
	added, err := checkpointGit(i.ctx, i.cwd, gitOptions{}, "-c", "core.quotePath=true", "diff", "--cached", "--raw", "--no-abbrev", "--no-renames", "--no-relative", "--ignore-submodules=none", "--no-color", "--no-ext-diff", "--no-textconv", "--ita-visible-in-index", "--diff-filter=A", "--", ".")
	if err != nil {
		return err
	}
	if added != "" {
		info := stagedAddition.ReplaceAllString(added, "$1 $2\t") + "\n"
		if _, err = i.git(info, "-c", "index.sparse=false", "update-index", "--index-info"); err != nil {
			return err
		}
	}
	files, err := i.git("", "ls-files", "--cached", "-z", "--", ".")
	if err == nil && files == "" {
		return errIgnoredCheckpoint
	}
	return err
}

func (i checkpointIndex) stageWorkspace(sparse bool, exclusions []string) error {
	mode := "-A"
	if prefix := gitRead(i.ctx, i.cwd, "rev-parse", "--show-prefix"); prefix != "" {
		o := gitRun(i.ctx, i.cwd, 5*time.Second, "check-ignore", "--no-index", "-q", "--", "./../"+filepath.Base(filepath.Clean(prefix)))
		if o.code == 0 {
			if err := i.seedIgnoredWorkspace(); err != nil {
				return err
			}
			mode = "-u"
		}
	}
	args := []string{"add"}
	if sparse {
		args = append(args, "--sparse")
	}
	paths := []string{mode, "--", "."}
	if len(exclusions) > 0 {
		var input strings.Builder
		for _, rel := range exclusions {
			input.WriteString("./" + rel)
			input.WriteByte(0)
		}
		o := gitExec(i.ctx, i.cwd, 20*time.Second, gitOptions{stdin: input.String(), limit: 1 << 20}, "check-ignore", "--no-index", "-z", "--stdin")
		if o.code != 1 && o.code != 0 || o.outputClipped {
			return fmt.Errorf("checking excluded checkpoint paths: %s", o.stderr)
		}
		ignored := map[string]bool{}
		for p := range strings.SplitSeq(o.stdout, "\x00") {
			ignored[strings.TrimPrefix(p, "./")] = true
		}
		for _, rel := range exclusions {
			if !ignored[rel] {
				paths = append(paths, ":(exclude,literal)"+rel)
			}
		}
	}
	_, err := i.git("", append(append([]string{}, args...), paths...)...)
	var failure *checkpointGitError
	if !errors.As(err, &failure) || failure.code <= 0 {
		return err
	}
	// An unreadable file keeps its indexed contents. An embedded repository
	// without a commit cannot be represented as a gitlink.
	ctx, cancel := context.WithTimeout(i.ctx, 5*time.Second)
	defer cancel()
	i.ctx = ctx
	others, listErr := i.git("", "ls-files", "--others", "--exclude-standard", "-z", "--", ".")
	if listErr != nil {
		return err
	}
	candidates := 0
	for p := range strings.SplitSeq(others, "\x00") {
		if !strings.HasSuffix(p, "/") {
			continue
		}
		candidates++
		if candidates > 64 {
			return err
		}
		nested := filepath.Join(i.cwd, p)
		if folderExists(filepath.Join(nested, ".git")) && checkpointRefStatus(ctx, nested, "HEAD") == "missing" {
			paths = append(paths, ":(exclude,literal)"+p)
		}
	}
	args = append(args, "--ignore-errors")
	_, err = i.git("", append(args, paths...)...)
	if errors.As(err, &failure) && failure.code == 1 {
		return nil
	}
	return err
}
