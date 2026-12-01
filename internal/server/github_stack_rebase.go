package server

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// GitHub serves one aliased repository selection per open layer.
func (r githubDiscussionRequest) stackBranchAccess(ctx context.Context, ref object, layers []stackBranch) error {
	const name = "PullRequestBranchAccess"
	doc := storageContracts.GraphDocuments[name]
	arguments, selection, _ := strings.Cut(doc, "){")
	_, arguments, _ = strings.Cut(arguments, "(")
	selection = strings.TrimSuffix(selection, "}")
	var params, fields strings.Builder
	vars := object{}
	for i, layer := range layers {
		prefix := "_" + strconv.Itoa(i) + "_"
		params.WriteString(strings.ReplaceAll(arguments, "$", "$"+prefix))
		fields.WriteString(prefix + "repository:" + strings.ReplaceAll(selection, "$", "$"+prefix))
		vars[prefix+"owner"], vars[prefix+"name"], vars[prefix+"number"] = ref["owner"], ref["name"], layer.number
	}
	body := object{"operationName": name, "query": "query " + name + "(" + params.String() + "){" + fields.String() + "}", "variables": vars}
	result, f := r.apiRequest(ctx, "", body, githubHTTPOptions{typedGraphQL: true, quota: githubQuotaReserve})
	invalid := func(cause object) error {
		return r.stackError("GitHubStackResponseInvalidError", "GitHub returned an unreadable stack operation response.", cause)
	}
	if f != nil && result["data"] != nil && (f.cause["name"] == "GitHubApiResponseError" || f.cause["name"] == "GitHubApiNotFoundError") {
		f = stackAliasFailure(result, len(layers), f)
	}
	if f != nil {
		if f.cause["name"] == "~effect/graphql/GraphQLClientError" {
			return invalid(f.cause)
		}
		return githubPROperationError(r.operation, "runAction", f)
	}
	permitted := true
	for i := range layers {
		data := object{}
		if repo, ok := asObject(result["data"])["_"+strconv.Itoa(i)+"_repository"]; ok {
			data["repository"] = repo
		}
		shape := storageContracts.Roots["GitHub"+name]
		v, ok := decodeStoredShape(shape, data, "")
		if !ok {
			return invalid(githubGraphFailure(name, "DecodeError", settingShapeError(shape, data, "").Error()).cause)
		}
		pr := asObject(asObject(asObject(v)["repository"])["pullRequest"])
		head := asObject(pr["headRepository"])
		permitted = permitted && head != nil && (pr["maintainerCanModify"] == true || githubWritePermission(head["viewerPermission"]))
	}
	if !permitted {
		return r.stackError("GitHubStackPermissionError", "You cannot update every branch in this stack. Check write access and fork maintainer permissions before retrying.", nil)
	}
	return nil
}

// A batch-level error retains its original path. A layer-level error names the
// field in that layer's query, without the transport alias.
func stackAliasFailure(result object, count int, original *githubFailure) *githubFailure {
	groups := make([][]any, count)
	for _, v := range arrayField(result, "errors") {
		e := asObject(v)
		path := arrayField(e, "path")
		if len(path) == 0 {
			return original
		}
		field, _ := path[0].(string)
		index, rest, _ := strings.Cut(strings.TrimPrefix(field, "_"), "_")
		n, err := strconv.Atoi(index)
		if err != nil || n < 0 || n >= count || field != "_"+strconv.Itoa(n)+"_"+rest {
			return original
		}
		groups[n] = append(groups[n], object{"message": e["message"], "type": e["type"], "path": append([]any{rest}, path[1:]...)})
	}
	for _, group := range groups {
		if f := githubGraphErrors(group); f != nil {
			return f
		}
	}
	return original
}

var stackIndexLocked = regexp.MustCompile(`(?im)^fatal: unable to create ['"][^\r\n]*[/\\]index\.lock['"]: file exists\.?$`)

func (r githubDiscussionRequest) rebaseStack(ctx context.Context, ref object, stack *pinnedStack) error {
	if err := r.stackBranchAccess(ctx, ref, stack.layers); err != nil {
		return err
	}
	token := r.pinned
	if token == "" {
		var f *githubFailure
		token, f = r.server.repositoryToken(ctx, r.route)
		if f != nil {
			return githubPROperationError(r.operation, "runAction", f)
		}
	}
	dir, err := os.MkdirTemp("", "t3-stack-rebase-")
	worker := stackRebaseGit{ctx: ctx, request: r, dir: dir, layer: stack.layers[0]}
	if err != nil {
		return worker.failed("preparing", reviewFileCause(err, "makeTempDirectoryScoped", filepath.Join(os.TempDir(), "t3-stack-rebase-")))
	}
	defer os.RemoveAll(dir)
	remote := "https://" + strings.ToLower(r.route.host) + "/" + r.route.repository + ".git"
	worker.options = gitOptions{limit: 1_000_000, worktreeProcess: true, env: []string{"GIT_TERMINAL_PROMPT=0"}, config: [][2]string{
		{"http." + remote + ".extraheader", "AUTHORIZATION: basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token))},
		{"user.name", "T3 Code"}, {"user.email", "noreply@t3.codes"},
	}}
	if _, err = worker.run("preparing", false, "init", "--quiet"); err != nil {
		return err
	}
	if _, err = worker.run("preparing", false, "remote", "add", "origin", remote); err != nil {
		return err
	}
	refspec := func(branch string) string { return "+refs/heads/" + branch + ":refs/remotes/origin/" + branch }
	fetch := []string{"fetch", "--quiet", "--no-tags", "origin", refspec(stack.base)}
	for _, layer := range stack.layers {
		fetch = append(fetch, refspec(layer.branch))
	}
	if _, err = worker.run("fetching", false, fetch...); err != nil {
		return err
	}

	parent := "origin/" + stack.base
	upstream := parent
	if sha := stack.mergedHead; sha != "" && !strings.HasPrefix(sha, "-") {
		ancestor, err := worker.run("reading the fork point", true, "merge-base", "--is-ancestor", sha, worker.layer.sha)
		if err != nil {
			return err
		}
		if ancestor.code == 0 {
			upstream = sha
		}
	}
	if upstream == parent {
		fork, err := worker.run("reading the fork point", false, "merge-base", parent, worker.layer.sha)
		if err != nil {
			return err
		}
		upstream = strings.TrimSpace(fork.stdout)
	}
	for i, layer := range stack.layers {
		worker.index, worker.layer = i, layer
		parent, err = worker.replay(parent, upstream)
		if err != nil {
			return err
		}
		upstream = layer.sha
	}
	return nil
}

type stackRebaseGit struct {
	ctx     context.Context
	request githubDiscussionRequest
	dir     string
	layer   stackBranch
	index   int
	options gitOptions
}

func (g *stackRebaseGit) failed(step string, cause object) error {
	message := fmt.Sprintf("Stack rebase stopped at PR #%s while %s. %d layers were rebased.", jsJSON(g.layer.number), step, g.index)
	return g.request.stackError("GitHubStackRebaseFailedError", message, namedCause("GitHubStackRebaseGitError", message, cause))
}

func (g *stackRebaseGit) run(step string, allowExit bool, args ...string) (gitOutput, error) {
	out := gitProcess(g.ctx, g.dir, 2*time.Minute, g.options, args...)
	where := " in cascadeRebaseStack: git (" + g.dir + ")"
	var cause object
	switch {
	case g.ctx.Err() != nil:
		return out, g.ctx.Err()
	case out.timedOut:
		cause = namedCause("VcsProcessTimeoutError", "VCS process timed out"+where+" after 120000ms", nil)
	case out.signal != "":
		command := "git " + strings.Join(args, " ")
		if runtime.GOOS == "linux" {
			command = "/usr/bin/env -C " + g.dir + " -- " + command
		}
		signal := namedCause("Error", "Process interrupted due to receipt of signal: '"+out.signal+"'", nil)
		problem := namedCause("PlatformError", "Unknown: ChildProcess.exitCode ("+command+")", signal)
		cause = namedCause("VcsProcessOutputReadError", "VCS process failed to read exitCode"+where, problem)
	case out.code < 0:
		cause = namedCause("VcsProcessSpawnError", "VCS process failed to spawn"+where, nil)
	case allowExit || out.code == 0:
		return out, nil
	default:
		detail := "Process exited with a non-zero status."
		if stackIndexLocked.MatchString(out.stderr) {
			detail = gitIndexLocked
		} else if probeAuthError.MatchString(out.stderr) {
			detail = "Authentication failed."
		} else if probeRateError.MatchString(out.stderr) {
			detail = "API rate limit exceeded."
		}
		cause = namedCause("VcsProcessExitError", fmt.Sprintf("VCS process failed%s exited with %d - %s", where, out.code, detail), nil)
	}
	return out, g.failed(step, cause)
}

func (g *stackRebaseGit) replay(parent, upstream string) (string, error) {
	sha := g.layer.sha
	if _, err := g.run("checking out", false, "checkout", "--quiet", "--detach", sha); err != nil {
		return "", err
	}
	rebased, err := g.run("rebasing", true, "rebase", "--quiet", "--onto", parent, upstream)
	if err != nil {
		return "", err
	}
	if rebased.code != 0 {
		_, _ = g.run("rebasing", true, "rebase", "--abort")
		n := jsJSON(g.layer.number)
		msg := fmt.Sprintf("PR #%s conflicts with the layer below it. %d layers were rebased; resolve #%s with `gh stack rebase` and push.", n, g.index, n)
		return "", g.request.stackError("GitHubStackRebaseFailedError", msg, namedCause("GitHubStackRebaseConflictError", msg, nil))
	}
	head, err := g.run("rebasing", false, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	next := strings.TrimSpace(head.stdout)
	if next != sha {
		ref := "refs/heads/" + g.layer.branch
		_, err = g.run("pushing", false, "push", "--quiet", "--force-with-lease="+ref+":"+sha, "origin", next+":"+ref)
	}
	return next, err
}
