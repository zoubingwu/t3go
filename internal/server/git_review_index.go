package server

import (
	"cmp"
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type reviewIndex struct {
	dir, path string
	omitted   bool
}

func (idx reviewIndex) close() {
	if idx.dir != "" {
		os.RemoveAll(idx.dir)
	}
}
func (idx reviewIndex) options(limit int) gitOptions {
	opt := gitOptions{limit: limit}
	if idx.path != "" {
		opt.env = []string{"GIT_INDEX_FILE=" + idx.path}
	}
	return opt
}
func copyReviewIndex(source, target string) error {
	in, e := os.Open(source)
	if e != nil {
		return e
	}
	defer in.Close()
	info, e := in.Stat()
	if e != nil {
		return e
	}
	out, e := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	_, e = io.Copy(out, in)
	end := out.Close()
	if e != nil {
		return e
	}
	if end != nil {
		return end
	}
	t := info.ModTime().Truncate(time.Second)
	return os.Chtimes(target, t, t)
}
func prepareReviewIndex(ctx context.Context, root string, paths []string, only string) (reviewIndex, error) {
	idx := reviewIndex{}
	list := func(withTree bool) gitOutput {
		args := []string{"ls-files", "--others", "--exclude-standard"}
		if withTree {
			args = append(args, "--with-tree=HEAD")
		}
		args = append(args, "-z", "--")
		return gitRun(ctx, root, 30*time.Second, append(args, paths...)...)
	}
	isolated := only != "" && len(paths) == 1
	o := list(isolated)
	if isolated && o.code != 0 {
		o = list(false)
	}
	if o.code != 0 || o.outputClipped {
		idx.omitted = true
		return idx, nil
	}
	names := []string{}
	for name := range strings.SplitSeq(o.stdout, "\x00") {
		if name != "" && (only == "" || only == name || name == only+"/") {
			names = append(names, name)
		}
	}
	if len(names) > 5000 {
		idx.omitted = true
		return idx, nil
	}
	if len(names) == 0 {
		return idx, nil
	}
	deleted := map[string]bool{}
	if !isolated {
		out := gitRun(ctx, root, 30*time.Second, "diff", "--cached", "--no-renames", "--name-only", "--diff-filter=D", "-z", "HEAD", "--")
		for v := range strings.SplitSeq(out.stdout, "\x00") {
			deleted[v] = true
		}
	}
	type entry struct {
		path string
		size int64
	}
	candidates := []entry{}
	for _, name := range names {
		if deleted[name] {
			continue
		}
		full := filepath.Join(root, name)
		if strings.HasSuffix(name, "/") && gitRun(ctx, full, 5*time.Second, "rev-parse", "--verify", "--quiet", "HEAD").code == 1 {
			continue
		}
		var size int64
		if info, e := os.Lstat(full); e == nil && info.Mode().IsRegular() {
			size = info.Size()
		}
		candidates = append(candidates, entry{name, size})
	}
	slices.SortStableFunc(candidates, func(a, b entry) int { return cmp.Compare(a.size, b.size) })
	names = names[:0]
	var size int64
	for _, v := range candidates {
		size += v.size
		if size > 256<<20 {
			idx.omitted = true
			break
		}
		names = append(names, v.path)
	}
	if len(names) == 0 {
		return idx, nil
	}
	dir, e := os.MkdirTemp("", "t3go-review-index-")
	if e != nil {
		return idx, e
	}
	idx.dir = dir
	idx.path = filepath.Join(dir, "index")
	opt := idx.options(reviewMetaLimit)
	cfg := []string{"-c", "core.splitIndex=false", "-c", "splitIndex.sharedIndexExpire=never"}
	if !isolated {
		index := gitRead(ctx, root, "rev-parse", "--path-format=absolute", "--git-path", "index")
		if _, e = os.Stat(index); os.IsNotExist(e) {
			_, e = reviewGit(ctx, root, "review.emptyIndex", opt, false, "read-tree", "--empty")
		} else if e == nil {
			e = copyReviewIndex(index, idx.path)
		}
		if e == nil {
			_, e = reviewGit(ctx, root, "readUnifiedWorkingTreeReviewDiff.expandSplitIndex", opt, false, append(slices.Clone(cfg), "update-index", "--no-split-index")...)
		}
		if e != nil {
			idx.close()
			return reviewIndex{}, e
		}
	}
	opt.stdin = strings.Join(names, "\x00") + "\x00"
	_, e = reviewGit(ctx, root, "readUnifiedWorkingTreeReviewDiff.addUntracked", opt, false, append(cfg, "-c", "core.preloadIndex=false", "-c", "core.sparseCheckout=false", "--literal-pathspecs", "add", "--intent-to-add", "--pathspec-from-file=-", "--pathspec-file-nul")...)
	if e != nil {
		idx.close()
		return reviewIndex{}, e
	}
	return idx, nil
}
