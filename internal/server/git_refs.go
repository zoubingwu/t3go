package server

import (
	"cmp"
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"
)

type gitRef struct {
	Name       string  `json:"name"`
	Remote     bool    `json:"isRemote"`
	Current    bool    `json:"current"`
	Default    bool    `json:"isDefault"`
	Worktree   *string `json:"worktreePath"`
	RemoteName string  `json:"remoteName,omitempty"`
	Upstream   string  `json:"upstreamRef,omitempty"`
	commit     int64
}
type gitRefSnapshot struct {
	read          time.Time
	refs          []gitRef
	paths         map[string]string
	defaultBranch string
	hasRemote     bool
}

func gitWorktrees(ctx context.Context, cwd, common string) map[string]string {
	args := []string{"--git-dir", common, "worktree", "list", "--porcelain"}
	o := gitRun(ctx, cwd, 5*time.Second, append(args, "-z")...)
	if o.code != 0 {
		o = gitRun(ctx, cwd, 5*time.Second, args...)
		o.stdout = strings.ReplaceAll(o.stdout, "\n", "\x00")
	}
	out := map[string]string{}
	for record := range strings.SplitSeq(o.stdout, "\x00\x00") {
		branch, path := "", ""
		prunable := false
		for field := range strings.SplitSeq(record, "\x00") {
			switch {
			case strings.HasPrefix(field, "worktree "):
				path = strings.TrimPrefix(field, "worktree ")
			case strings.HasPrefix(field, "branch refs/heads/"):
				branch = strings.TrimPrefix(field, "branch refs/heads/")
			case strings.HasPrefix(field, "prunable"):
				prunable = true
			}
		}
		if branch != "" && path != "" && path != common && !prunable {
			if _, err := os.Stat(path); err == nil {
				out[branch] = filepath.Clean(path)
			}
		}
	}
	return out
}
func readGitRefs(ctx context.Context, cwd string, paths map[string]string) (*gitRefSnapshot, error) {
	args := []string{"for-each-ref", "--format=%(refname)%09%(committerdate:unix)%09%(symref)%09%(upstream)", "refs/heads", "refs/remotes"}
	o := gitRun(ctx, cwd, 30*time.Second, args...)
	if o.code != 0 {
		return nil, o.failure("GitVcsDriver.listRefs.snapshotRefs", cwd, "Git ref snapshot enumeration failed.", len(args)+2)
	}
	remoteText := gitRead(ctx, cwd, "remote")
	allRemotes := strings.Split(remoteText, "\n")
	primary := "origin"
	if !slices.Contains(allRemotes, primary) && remoteText != "" {
		primary = allRemotes[0]
	}
	defaultRef := gitRead(ctx, cwd, "rev-parse", "--verify", "--quiet", "--symbolic-full-name", "refs/remotes/"+primary+"/HEAD")
	defaultBranch, ok := strings.CutPrefix(defaultRef, "refs/remotes/"+primary+"/")
	if !ok {
		defaultBranch = ""
	}
	snap := &gitRefSnapshot{read: time.Now(), paths: paths, hasRemote: remoteText != "", defaultBranch: defaultBranch}
	for line := range strings.SplitSeq(o.stdout, "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 4 || f[2] != "" {
			continue
		}
		ref := gitRef{}
		ref.commit, _ = strconv.ParseInt(f[1], 10, 64)
		if name, ok := strings.CutPrefix(f[0], "refs/heads/"); ok {
			ref.Name = name
			ref.Default = name == defaultBranch
			ref.Upstream = f[3]
			if path, ok := paths[name]; ok {
				ref.Worktree = &path
			}
		} else if name, ok := strings.CutPrefix(f[0], "refs/remotes/"); ok {
			ref.Name = name
			ref.Remote = true
			ref.RemoteName = remoteOf(name, allRemotes)
			ref.Default = defaultBranch != "" && name == primary+"/"+defaultBranch
		} else {
			continue
		}
		snap.refs = append(snap.refs, ref)
	}
	order := collate.New(language.AmericanEnglish)
	slices.SortStableFunc(snap.refs, func(a, b gitRef) int {
		if a.Remote != b.Remote {
			if a.Remote {
				return 1
			}
			return -1
		}
		if a.commit != b.commit {
			return cmp.Compare(b.commit, a.commit)
		}
		return order.CompareString(a.Name, b.Name)
	})
	return snap, nil
}
func (slot *gitBranchSlot) list(ctx context.Context, r gitInput, root string) (object, error) {
	snap := slot.snapshot
	read := snap == nil || time.Since(snap.read) > 2*time.Minute || r.refresh && slot.fetched.Swap(false)
	if read || r.refresh {
		paths := gitWorktrees(ctx, r.cwd, slot.key)
		if read || time.Since(snap.read) > 5*time.Second || !maps.Equal(paths, snap.paths) {
			var err error
			snap, err = readGitRefs(ctx, r.cwd, paths)
			if err != nil {
				return nil, err
			}
			slot.snapshot = snap
		}
	}
	head := gitRead(ctx, r.cwd, "symbolic-ref", "--quiet", "HEAD")
	current, _ := strings.CutPrefix(head, "refs/heads/")
	locals := map[string]bool{}
	for _, ref := range snap.refs {
		if !ref.Remote {
			locals[ref.Name] = true
		}
	}
	refs := slices.Clone(snap.refs)
	if current != "" && !locals[current] && gitRun(ctx, r.cwd, 5*time.Second, "show-ref", "--verify", "--quiet", head).code == 0 {
		refs = append(refs, gitRef{Name: current, Default: current == snap.defaultBranch})
		locals[current] = true
	}
	query := strings.ToLower(r.query)
	var groups [3][]gitRef
	for _, ref := range refs {
		if (r.kind == "local" && ref.Remote) || (r.kind == "remote" && !ref.Remote) || !strings.Contains(strings.ToLower(ref.Name), query) {
			continue
		}
		if !r.matching && ref.Remote && ref.RemoteName == "origin" && locals[strings.TrimPrefix(ref.Name, "origin/")] {
			continue
		}
		ref.Current = !ref.Remote && ref.Name == current
		if root != "" {
			if ref.Current {
				ref.Worktree = &root
			} else if ref.Worktree != nil && *ref.Worktree == root {
				ref.Worktree = nil
			}
		}
		group := 2
		if ref.Current {
			group = 0
		} else if ref.Default {
			group = 1
		}
		groups[group] = append(groups[group], ref)
	}
	page := slices.Concat(groups[:]...)
	total := len(page)
	start := min(r.cursor, total)
	end := start + min(total-start, r.limit)
	var next any
	if end < total {
		next = end
	}
	out := object{"refs": append([]gitRef{}, page[start:end]...), "isRepo": true, "hasPrimaryRemote": snap.hasRemote, "nextCursor": next, "totalCount": total}
	if root != "" {
		if physical, err := filepath.EvalSymlinks(absDir(r.cwd)); err == nil {
			out["isAtRepositoryRoot"] = filepath.Clean(physical) == filepath.Clean(root)
		}
	}
	return out, nil
}
