package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

var guideCommitHash = regexp.MustCompile("^[a-f0-9]{7,64}$")

func guideFailureDetail(err error) string {
	var f *rpcFailure
	if errors.As(err, &f) {
		if d := str(f.value, "detail"); d != "" {
			return d
		}
		return "The review guide could not be written."
	}
	return err.Error()
}

type guideRepository struct{ root, remote string }

func guideGit(ctx context.Context, root string, args ...string) (string, error) {
	out := gitExec(ctx, root, 5*time.Minute, gitOptions{limit: 64 << 20, worktreeProcess: true}, args...)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if out.code != 0 || out.timedOut {
		switch {
		case out.timedOut:
			return "", errors.New("Git command timed out.")
		case out.code < 0:
			return "", errors.New("Failed to spawn Git process.")
		default:
			return "", errors.New("Git command exited with a non-zero status.")
		}
	}
	if out.outputClipped {
		return "", errors.New("Git command output exceeded the allowed size.")
	}
	return out.stdout, nil
}

func (r guideRepository) fetch(ctx context.Context, ref string) error {
	_, err := guideGit(ctx, r.root, "fetch", "--quiet", "--no-tags", "--", r.remote, ref)
	return err
}

func (r guideRepository) head(ctx context.Context, layer object) (string, error) {
	n := jsJSON(layer["number"])
	sha := strings.ToLower(str(layer, "headSha"))
	if !guideCommitHash.MatchString(sha) {
		return "", fmt.Errorf("The host reported a head for #%s that is not a commit hash.", n)
	}
	branch := str(layer, "headBranch")
	candidates := [][2]string{{"local objects", ""}}
	if len(sha) == 40 || len(sha) == 64 {
		candidates = append(candidates, [2]string{"the commit", sha})
	}
	branchRef := "refs/heads/" + branch
	prRef := "refs/pull/" + n + "/head"
	candidates = append(candidates, [2]string{"branch " + branch, branchRef}, [2]string{prRef, prRef})
	var failures []string
	for _, c := range candidates {
		var err error
		if c[1] == branchRef {
			_, err = guideGit(ctx, r.root, "check-ref-format", branchRef)
		}
		if err == nil && c[1] != "" {
			err = r.fetch(ctx, c[1])
		}
		if err == nil {
			var resolved string
			resolved, err = guideGit(ctx, r.root, "rev-parse", "--verify", sha+"^{commit}")
			resolved = strings.TrimSpace(resolved)
			if err == nil && strings.HasPrefix(resolved, sha) {
				return resolved, nil
			}
			if err == nil {
				err = fmt.Errorf("%s names %s here, a branch or tag rather than the commit.", sha, resolved)
			}
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		failures = append(failures, c[0]+": "+guideFailureDetail(err))
	}
	return "", fmt.Errorf("Could not find head %s of #%s. %s", sha, n, strings.Join(failures, " "))
}

func guideRemote(ctx context.Context, root string, locator object) (guideRepository, error) {
	names, err := guideGit(ctx, root, "remote")
	if err != nil {
		return guideRepository{}, err
	}
	first := str(locator, "remoteName")
	remotes := strings.Split(strings.TrimSpace(names), "\n")
	for _, name := range append([]string{first}, slices.DeleteFunc(remotes, func(n string) bool { return n == first || n == "" })...) {
		for _, args := range [][]string{{"remote", "get-url", "--", name}, {"config", "--get-all", "remote." + name + ".url"}} {
			value, err := guideGit(ctx, root, args...)
			line, _, _ := strings.Cut(value, "\n")
			if err == nil && identityRemote(strings.TrimSpace(line)) == str(locator, "remoteUrl") {
				return guideRepository{root, name}, nil
			}
		}
	}
	return guideRepository{}, errors.New("This project's checkout no longer has a remote for the pull request's repository.")
}

func (s *Server) writePullGuide(ctx context.Context, ref, project, locator, detail object, id string) (object, error) {
	var activity, stack object
	err := reviewParallel(ctx, func(ctx context.Context) error {
		reader, err := s.cachedPullReader(ctx, "activity", ref)
		if err != nil {
			return err
		}
		activity, err = reader.cachedActivity(ctx, ref)
		return err
	}, func(ctx context.Context) error {
		v, _ := s.pullStack(ctx, ref)
		stack = asObject(v)
		return nil
	})
	if err != nil {
		return nil, err
	}
	root := str(project, "workspaceRoot")
	repo, err := guideRemote(ctx, root, locator)
	if err != nil {
		return nil, err
	}
	base := str(detail, "baseBranch")
	if _, err = guideGit(ctx, root, "check-ref-format", "--branch", base); err != nil {
		return nil, err
	}
	if strings.HasPrefix(base, "+") || strings.Contains(base, ":") {
		return nil, errors.New("The pull request's base branch name is not one git can fetch.")
	}
	baseRef := "refs/t3/review-guide/" + id + "/base"
	if err = repo.fetch(ctx, "+refs/heads/"+base+":"+baseRef); err != nil {
		return nil, err
	}
	cleanup := context.WithoutCancel(ctx)
	defer guideGit(cleanup, root, "update-ref", "-d", baseRef)
	head, err := repo.head(ctx, detail)
	if err != nil {
		return nil, err
	}
	layers := mapPullReadsLimit(ctx, arrayField(stack, "layers"), 4, func(layer any) object {
		l := maps.Clone(asObject(layer))
		if l["number"] == detail["number"] {
			l["headSha"] = detail["headSha"]
		} else if l["headSha"] != nil {
			sha, e := repo.head(ctx, l)
			if e != nil {
				l["headSha"] = nil
			} else {
				l["headSha"] = sha
			}
		}
		return l
	})
	workdir := filepath.Join(s.Base, "worktrees")
	if err = os.MkdirAll(workdir, 0700); err != nil {
		return nil, err
	}
	temp, err := os.MkdirTemp(workdir, "review-guide-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(temp)
	checkout := filepath.Join(temp, "checkout")
	if _, err = guideGit(ctx, root, "-c", "core.hooksPath=/dev/null", "worktree", "add", "--detach", "--quiet", checkout, head); err != nil {
		return nil, err
	}
	defer guideGit(cleanup, root, "worktree", "remove", "--force", checkout)
	merge, err := guideGit(ctx, checkout, "merge-base", baseRef, "HEAD")
	if err != nil {
		return nil, err
	}
	baseSHA := strings.TrimSpace(merge)
	diff := func(args ...string) (string, error) {
		return guideGit(ctx, checkout, append(append([]string{"-c", "core.quotePath=false", "diff", "--src-prefix=a/", "--dst-prefix=b/"}, args...), baseSHA+"...HEAD")...)
	}
	names, err := diff("--name-only", "-z")
	if err != nil {
		return nil, err
	}
	patch, err := diff("--unified=0", "--no-color", "--no-ext-diff", "--no-textconv")
	if err != nil {
		return nil, err
	}
	settings, err := s.settings()
	if err != nil {
		return nil, err
	}
	projectID := str(project, "id")
	settings = maps.Clone(settings)
	overrides := asObject(asObject(settings[projectOverrides])[projectID])
	for _, key := range []string{"reviewGuideInstructions", "reviewGuideModelSelection", "sourceControlWriterModelSelection", "textGenerationModelSelection"} {
		if v, ok := overrides[key]; ok {
			settings[key] = v
		}
	}
	model, runner, err := s.guideModels(settings, projectID)
	if err != nil {
		return nil, err
	}
	prompt := buildGuidePrompt(detail, activity, baseSHA, layers, str(settings, "reviewGuideInstructions"))
	generated, err := s.generateStructuredText(ctx, checkout, root, prompt, "ReviewGuideOutput", guideTemplate.Schema, runner, settings)
	if err != nil {
		return nil, err
	}
	guide := normalizeGuide(generated, names, patch)
	guide["headSha"], guide["generatedAt"], guide["modelSelection"] = detail["headSha"], now(), model
	return guide, nil
}
