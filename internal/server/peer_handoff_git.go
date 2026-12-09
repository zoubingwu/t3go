package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var handoffHash = regexp.MustCompile("^(?:[0-9a-f]{40}|[0-9a-f]{64})$")
var handoffKey = regexp.MustCompile("^[a-zA-Z0-9_-]{1,128}$")

const maxHandoffBytes = 50 << 20

// Every checkout and private-index operation disables repository hooks and external filters.
type handoffGit struct {
	root        string
	config, env []string
}

func newHandoffGit(ctx context.Context, root string) (handoffGit, error) {
	g := handoffGit{root: root, config: []string{"-c", "core.hooksPath=" + os.DevNull, "-c", "submodule.recurse=false", "-c", "core.fsmonitor=false", "-c", "core.sparseCheckout=false", "-c", "fetch.writeCommitGraph=false"}, env: append(serverGitEnvironment(), "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0", "GIT_LFS_SKIP_SMUDGE=1", "GIT_AUTHOR_NAME=T3 Code", "GIT_AUTHOR_EMAIL=t3@localhost", "GIT_COMMITTER_NAME=T3 Code", "GIT_COMMITTER_EMAIL=t3@localhost")}
	for _, k := range []string{"post-checkout", "reference-transaction", "post-merge", "post-rewrite", "post-index-change"} {
		g.config = append(g.config, "-c", "hook."+k+".enabled=false")
	}
	keys, err := g.run(ctx, "config", "--name-only", "--null", "--list")
	if err != nil {
		return g, err
	}
	for _, key := range strings.Split(keys, "\x00") {
		prefix, leaf, ok := strings.Cut(key, ".")
		if !ok {
			continue
		}
		idx := strings.LastIndexByte(leaf, '.')
		if idx < 1 {
			continue
		}
		name := prefix + "." + leaf[:idx]
		switch prefix {
		case "hook":
			g.config = append(g.config, "-c", name+".enabled=false")
		case "filter":
			g.config = append(g.config, "-c", name+".required=false", "-c", name+".process=", "-c", name+".smudge=", "-c", name+".clean=")
		}
	}
	return g, nil
}
func (g handoffGit) run(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append(append([]string{}, g.config...), args...)...)
	cmd.Dir = g.root
	cmd.Env = g.env
	b, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			return "", fmt.Errorf("git %s: %s", args[0], strings.TrimSpace(string(ee.Stderr)))
		}
		return "", err
	}
	return strings.TrimSuffix(string(b), "\n"), nil
}

type packedHandoff struct {
	file, tip, snapshot string
	branch              any
	size                int64
}

func (g handoffGit) checkTree(ctx context.Context, rev string) error {
	tree, err := g.run(ctx, "ls-tree", "-rz", rev)
	if err != nil {
		return err
	}
	for _, entry := range strings.Split(tree, "\x00") {
		if strings.HasPrefix(entry, "160000 ") {
			return errors.New("This checkout contains a submodule or embedded repository. Its files cannot be moved by this server.")
		}
	}
	// Git grep reports exit 1 for no matching paths.
	cmd := exec.CommandContext(ctx, "git", append(append([]string{}, g.config...), "grep", "--no-textconv", "-I", "-q", "-F", "version https://git-lfs.github.com/spec/v1", rev, "--")...)
	cmd.Dir = g.root
	cmd.Env = g.env
	err = cmd.Run()
	if err == nil {
		return errors.New("This checkout contains Git LFS pointers. Its files cannot be moved by this server.")
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		return nil
	}
	return err
}
func packHandoff(ctx context.Context, root, id, dir string) (packedHandoff, error) {
	var out packedHandoff
	g, err := newHandoffGit(ctx, root)
	if err != nil {
		return out, err
	}
	out.tip, err = g.run(ctx, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return out, fmt.Errorf("%s is not a git checkout with a commit.", root)
	}
	g.root, err = g.run(ctx, "rev-parse", "--show-toplevel")
	if err != nil {
		return out, err
	}
	if err = g.checkTree(ctx, out.tip); err != nil {
		return out, err
	}
	if branch, e := g.run(ctx, "symbolic-ref", "--short", "-q", "HEAD"); e == nil {
		out.branch = branch
	}
	idx, err := g.run(ctx, "rev-parse", "--path-format=absolute", "--git-path", "index")
	if err != nil {
		return out, err
	}
	tmp := filepath.Join(dir, "index")
	private := g
	private.env = append(append([]string{}, g.env...), "GIT_INDEX_FILE="+tmp)
	data, err := os.ReadFile(idx)
	if err == nil {
		err = os.WriteFile(tmp, data, 0600)
	} else if errors.Is(err, os.ErrNotExist) {
		_, err = private.run(ctx, "read-tree", out.tip)
	}
	if err != nil {
		return out, err
	}
	staged, err := private.run(ctx, "write-tree")
	if err != nil {
		return out, err
	}
	if _, err = private.run(ctx, "add", "-A", "--", "."); err != nil {
		return out, err
	}
	tree, err := private.run(ctx, "write-tree")
	if err != nil {
		return out, err
	}
	if err = g.checkTree(ctx, tree); err != nil {
		return out, err
	}
	if err = g.checkTree(ctx, staged); err != nil {
		return out, err
	}
	out.snapshot, err = g.run(ctx, "commit-tree", tree, "-p", out.tip, "-m", "T3 Code handoff snapshot")
	if err != nil {
		return out, err
	}
	prefix := "refs/t3code/handoff/" + id + "/"
	refs := []string{prefix + "snapshot"}
	if _, err = g.run(ctx, "update-ref", refs[0], out.snapshot, ""); err != nil {
		return out, err
	}
	defer g.run(context.WithoutCancel(ctx), "update-ref", "-d", refs[0], out.snapshot)
	tipTree, err := g.run(ctx, "rev-parse", out.tip+"^{tree}")
	if err != nil {
		return out, err
	}
	if staged != tipTree {
		commit, e := g.run(ctx, "commit-tree", staged, "-p", out.tip, "-m", "T3 Code handoff index")
		if e != nil {
			return out, e
		}
		ref := prefix + "index"
		if _, e = g.run(ctx, "update-ref", ref, commit, ""); e != nil {
			return out, e
		}
		defer g.run(context.WithoutCancel(ctx), "update-ref", "-d", ref, commit)
		refs = append(refs, ref)
	}
	out.file = filepath.Join(dir, "handoff.bundle")
	bundleArgs := append([]string{"bundle", "create", out.file}, refs...)
	if remotes, e := g.run(ctx, "for-each-ref", "--count=1", "--format=%(refname)", "refs/remotes/origin/"); e == nil && remotes != "" {
		bundleArgs = append(bundleArgs, "--not", "--remotes=origin")
	}
	if _, err = g.run(ctx, bundleArgs...); err != nil {
		return out, err
	}
	st, err := os.Stat(out.file)
	if err != nil {
		return out, err
	}
	out.size = st.Size()
	if out.size > maxHandoffBytes {
		return out, errors.New("The bundle exceeds the 50 MiB handoff limit.")
	}
	return out, nil
}
func (s *Server) receiveHandoffBundle(ctx context.Context, root, id string, caller mcpCaller, b object) (any, any, func(), error) {
	no := func(err error) (any, any, func(), error) { return nil, nil, nil, err }
	aid := rawString(b, "attachmentId")
	if pendingParts(aid) == nil {
		return no(errors.New("The bundle must be a pending upload from t3_attachment_prepare_upload."))
	}
	owner, ok := s.mcpUploadOwners.Load(aid)
	if !ok || owner.(mcpUploadOwner).id != "client:"+caller.ID {
		return no(errors.New("Only the caller that prepared a pending upload can import it."))
	}
	_, src, side, err := s.openPendingFiles(aid)
	if side != nil {
		side.Close()
	}
	if err != nil {
		return no(errors.New("The bundle upload was not found. Upload it again."))
	}
	defer src.Close()
	defer s.deletePendingAttachment(aid)
	defer s.mcpUploadOwners.Delete(aid)
	tmp, err := os.CreateTemp("", "t3-handoff-*.bundle")
	if err != nil {
		return no(err)
	}
	defer os.Remove(tmp.Name())
	n, err := io.Copy(tmp, io.LimitReader(src, maxHandoffBytes+1))
	closeErr := tmp.Close()
	if err != nil {
		return no(err)
	}
	if closeErr != nil {
		return no(closeErr)
	}
	if n > maxHandoffBytes {
		return no(errors.New("The bundle exceeds the 50 MiB handoff limit."))
	}
	tip, snap := rawString(b, "tip"), rawString(b, "snapshot")
	if !handoffKey.MatchString(id) || !handoffHash.MatchString(tip) || !handoffHash.MatchString(snap) {
		return no(errors.New("Invalid handoff revision."))
	}
	g, err := newHandoffGit(ctx, root)
	if err != nil {
		return no(err)
	}
	if _, err = g.run(ctx, "bundle", "verify", tmp.Name()); err != nil {
		return no(err)
	}
	heads, err := g.run(ctx, "bundle", "list-heads", tmp.Name())
	if err != nil {
		return no(err)
	}
	refs := map[string]string{}
	for line := range strings.SplitSeq(heads, "\n") {
		hash, ref, ok := strings.Cut(line, " ")
		if ok {
			refs[ref] = hash
		}
	}
	prefix := "refs/t3code/handoff/" + id + "/"
	if refs[prefix+"snapshot"] != snap {
		return no(errors.New("The bundle does not contain its advertised snapshot."))
	}
	if _, err = g.run(ctx, "bundle", "unbundle", tmp.Name()); err != nil {
		return no(err)
	}
	index := tip
	if staged := refs[prefix+"index"]; staged != "" {
		if !handoffHash.MatchString(staged) {
			return no(errors.New("Invalid staged revision."))
		}
		index = staged
	}
	for _, rev := range []string{snap, index} {
		if rev != tip {
			parent, e := g.run(ctx, "rev-parse", rev+"^")
			if e != nil || parent != tip {
				return no(errors.New("The bundle snapshot has a different parent."))
			}
		}
		if e := g.checkTree(ctx, rev); e != nil {
			return no(e)
		}
	}
	settings, err := s.settings()
	if err != nil {
		return no(err)
	}
	parent := worktreeDirectory(s, settings)
	if parent == "" {
		return no(errors.New("This environment's worktree location is not usable. Fix it in Settings → Storage."))
	}
	branch := rawString(b, "branch")
	name := "handoff-" + id
	target := any(nil)
	if branch != "" {
		if strings.HasPrefix(branch, "-") {
			return no(errors.New("Invalid handoff branch."))
		}
		if _, err = g.run(ctx, "check-ref-format", "refs/heads/"+branch); err != nil {
			return no(err)
		}
		name = strings.TrimSpace(strings.ReplaceAll(branch, "/", "-"))
		if name == "." || name == ".." || name == "" || strings.ContainsAny(name, "\\:") {
			name = "handoff-" + id
		}
	}
	dir := filepath.Join(parent, filepath.Base(root))
	if err = os.MkdirAll(dir, 0700); err != nil {
		return no(err)
	}
	path := filepath.Join(dir, name)
	if _, e := os.Lstat(path); !errors.Is(e, os.ErrNotExist) {
		path += "-" + id[:min(8, len(id))]
	}
	if _, e := os.Lstat(path); !errors.Is(e, os.ErrNotExist) {
		return no(errors.New("A checkout already sits where this one would go."))
	}
	cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	ref := "refs/heads/" + branch
	prior := ""
	moved := false
	worktree := false
	undo := func() {
		c, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		if worktree {
			_, _ = g.run(c, "worktree", "remove", "--force", path)
		}
		if moved {
			if prior == "" {
				_, _ = g.run(c, "update-ref", "-d", ref, tip)
			} else {
				_, _ = g.run(c, "update-ref", ref, prior, tip)
			}
		}
	}
	add := []string{"worktree", "add", "--no-checkout", "--detach", path, tip}
	if branch != "" {
		prior, _ = g.run(ctx, "rev-parse", "--verify", ref)
		list, e := g.run(ctx, "worktree", "list", "--porcelain")
		if e != nil {
			return no(e)
		}
		checked := strings.Contains("\n"+list+"\n", "\nbranch "+ref+"\n")
		if checked && prior != tip {
			return no(fmt.Errorf("The branch %s is checked out in another worktree here and differs. Switch that checkout off it, then hand off again.", branch))
		}
		if !checked {
			if prior != "" && prior != tip {
				if _, e = g.run(ctx, "merge-base", "--is-ancestor", prior, tip); e != nil {
					return no(errors.New("The destination branch has diverged."))
				}
			}
			if prior != tip {
				if _, e = g.run(ctx, "update-ref", ref, tip, prior); e != nil {
					return no(e)
				}
				moved = true
			}
			add = []string{"worktree", "add", "--no-checkout", path, branch}
			target = branch
		}
	}
	if _, err = g.run(ctx, add...); err != nil {
		undo()
		return no(err)
	}
	worktree = true
	wg, err := newHandoffGit(cleanCtx, path)
	if err == nil {
		var head string
		head, err = wg.run(ctx, "rev-parse", "HEAD")
		if err == nil && head != tip {
			err = errors.New("The branch moved while the handed-off work was being checked out.")
		}
	}
	if err == nil {
		_, err = wg.run(ctx, "read-tree", "--reset", "-u", snap)
	}
	if err == nil {
		_, err = wg.run(ctx, "read-tree", index)
	}
	if err != nil {
		undo()
		return no(err)
	}
	return path, target, undo, nil
}
