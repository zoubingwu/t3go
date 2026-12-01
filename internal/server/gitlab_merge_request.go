package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

type gitLabFailure struct {
	detail string
	cause  object
}

func gitLabError(name, operation, detail string, cause object) *gitLabFailure {
	return &gitLabFailure{detail, namedCause(name, "GitLab CLI failed in "+operation+": "+detail, cause)}
}

func classifyGlabExit(cwd, reference, stderr string, code int) *gitLabFailure {
	text := strings.ToLower(stderr)
	contains := func(patterns ...string) bool {
		for _, p := range patterns {
			if strings.Contains(text, p) {
				return true
			}
		}
		return false
	}
	kind, detail, reason := "GitLabCliCommandError", "GitLab CLI command failed.", "Process exited with a non-zero status."
	switch {
	case contains("glab auth login", "invalid_grant", "authentication failed", "not logged in", "no oauth token", "unauthorized"):
		kind, detail, reason = "GitLabCliAuthenticationError", "GitLab CLI is not authenticated. Run `glab auth login` and retry.", "Authentication failed."
	case contains("api rate limit", "rate limit exceeded", "secondary rate limit", "too many requests", "http 429"):
		kind, detail, reason = "GitLabCliRateLimitError", "GitLab API rate limit exceeded.", "API rate limit exceeded."
	case reference != "" && contains("not found", "404"):
		kind, detail, reason = "GitLabMergeRequestNotFoundError", "Merge request "+reference+" was not found. Check the MR number or URL and try again.", "Merge request not found."
	}
	message := fmt.Sprintf("VCS process failed in GitLabCli.execute: glab (%s) exited with %d - %s", cwd, code, reason)
	return gitLabError(kind, "execute", detail, namedCause("VcsProcessExitError", message, nil))
}

func gitLabHostName(raw string) string {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if _, rest, ok := strings.Cut(raw, "://"); ok {
		raw = rest
	}
	host, _, _ := strings.Cut(raw, "/")
	return host
}

func withholdGitLabToken(ctx context.Context, cwd, ref string) bool {
	host := gitLabHostName(os.Getenv("GITLAB_HOST"))
	if host == "" {
		host = "gitlab.com"
	}
	lower := strings.ToLower(ref)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		return gitLabHostName(lower) != host
	}
	if strings.TrimSpace(os.Getenv("GITLAB_TOKEN")) == "" && strings.TrimSpace(os.Getenv("GITLAB_ACCESS_TOKEN")) == "" && strings.TrimSpace(os.Getenv("OAUTH_TOKEN")) == "" {
		return false
	}
	out := gitRun(ctx, cwd, 5*time.Second, "remote", "-v")
	if out.code != 0 || out.outputClipped {
		return true
	}
	hostname := (&url.URL{Host: host}).Hostname()
	for line := range strings.SplitSeq(out.stdout, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		remote, _ := gitRemoteHost(f[1])
		if remote != "" && (&url.URL{Host: remote}).Hostname() != hostname {
			return true
		}
	}
	return false
}

func runGlab(ctx context.Context, cwd, ref string, args ...string) (string, *gitLabFailure) {
	out, _, err := runGlabLimited(ctx, cwd, ref, 1_000_000, args...)
	return out, err
}
func runGlabLimited(ctx context.Context, cwd, ref string, limit int, args ...string) (string, bool, *gitLabFailure) {
	env := serverGitEnvironment()
	if withholdGitLabToken(ctx, cwd, ref) {
		env = append(env, "GITLAB_TOKEN=", "GITLAB_ACCESS_TOKEN=", "OAUTH_TOKEN=")
	}
	for _, slots := range []chan struct{}{nonGitProcesses, vcsProcesses} {
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		case <-ctx.Done():
			return "", false, gitLabError("GitLabCliCommandError", "execute", ctx.Err().Error(), nil)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "glab", args...)
	cmd.Dir, cmd.Env = cwd, env
	isolateWorktreeProcess(cmd)
	out, diag := cappedOutput{limit: limit}, cappedOutput{limit: 1_000_000}
	cmd.Stdout, cmd.Stderr = &out, &diag
	err := cmd.Run()
	switch {
	case err == nil:
		return out.b.String(), out.truncated, nil
	case ctx.Err() != nil:
		return "", false, gitLabError("GitLabCliCommandError", "execute", "GitLab CLI command failed.", namedCause("VcsProcessTimeoutError", "VCS process timed out in GitLabCli.execute: glab ("+cwd+") after 30000ms", nil))
	case cmd.ProcessState != nil:
		return "", false, classifyGlabExit(cwd, ref, diag.b.String(), cmd.ProcessState.ExitCode())
	default:
		code, label := "ENOENT", "NotFound"
		if errors.Is(err, os.ErrPermission) {
			code, label = "EACCES", "PermissionDenied"
		}
		cause := namedCause("Error", "spawn glab "+code, nil)
		cause = namedCause("PlatformError", label+": ChildProcess.spawn ("+displayCommand("glab", args)+")", cause)
		cause = namedCause("VcsProcessSpawnError", "VCS process failed to spawn in GitLabCli.execute: glab ("+cwd+")", cause)
		return "", false, gitLabError("GitLabCliUnavailableError", "execute", "GitLab CLI (`glab`) is required but not available on PATH.", cause)
	}
}

func gitLabDecodeFailure(message string) *gitLabFailure {
	inner := object{"_id": "Cause", "reasons": []object{{"_tag": "Fail", "error": object{"_tag": "SchemaError", "message": message}}}}
	return gitLabError("GitLabMergeRequestDecodeError", "getMergeRequest", "GitLab CLI returned invalid merge request JSON.", inner)
}

func gitLabProjectPath(project object) string {
	for _, key := range []string{"path_with_namespace", "pathWithNamespace"} {
		if s := str(project, key); s != "" {
			return s
		}
	}
	for _, key := range []string{"full_path", "fullPath", "path"} {
		if s := str(asObject(project["namespace"]), key); s != "" {
			return s
		}
	}
	return ""
}

// Provider responses retain optional JavaScript fields in schema diagnostics.
func forgeRecordError(id int, value any, path string) string {
	node := storageContracts.Nodes[id]
	if node.Type == "Objects" {
		if m, ok := value.(object); ok {
			for _, k := range node.Order {
				if v, present := m[k]; present {
					child := node.Fields[k]
					if _, valid := decodeStoredShape(child, v, k); !valid {
						return forgeRecordError(child, v, settingPath(path, k))
					}
				} else if slices.Contains(node.Required, k) {
					return "Missing key\n  at " + settingPath(path, k)
				}
			}
		}
	}
	if node.Type == "Union" {
		var members []int
		var flatten func(int)
		flatten = func(child int) {
			n := storageContracts.Nodes[child]
			if n.Type != "Union" {
				members = append(members, child)
				return
			}
			for _, member := range n.Members {
				flatten(member)
			}
		}
		flatten(id)
		var labels []string
		for _, m := range members {
			kind := storageContracts.Nodes[m].Type
			if _, ok := value.(object); ok && kind == "Objects" {
				return forgeRecordError(m, value, path)
			}
			if _, ok := value.(string); ok && kind == "DateTime" {
				return forgeRecordError(m, value, path)
			}
			label := shapeLabel(m)
			if kind == "Undefined" {
				label = "undefined"
			}
			labels = append(labels, label)
		}
		return "Expected " + strings.Join(labels, " | ") + "\n  at " + path
	}
	return strings.TrimSuffix(settingShapeError(id, value, path).Error(), "\n  at ")
}

func readGitLabMergeRequest(ctx context.Context, cwd, ref string) (*forgePull, *gitLabFailure) {
	raw, err := runGlab(ctx, cwd, ref, "mr", "view", "--output", "json", "--", ref)
	if err != nil {
		return nil, err
	}
	var v any
	if json.Unmarshal([]byte(strings.Trim(raw, jsWhitespace)), &v) != nil {
		return nil, gitLabDecodeFailure("Expected a valid JSON string")
	}
	shape := storageContracts.Roots["GitLabMergeRequest"]
	decoded, ok := decodeStoredShape(shape, v, "")
	if !ok {
		return nil, gitLabDecodeFailure(forgeRecordError(shape, v, ""))
	}
	pr, id := gitLabPullRecord(decoded.(object))
	if id != "" {
		setGitLabSourceProject(pr, readGitLabProjectPath(ctx, cwd, id))
	}
	return pr, nil
}

func readGitLabProjectPath(ctx context.Context, cwd, id string) string {
	raw, err := runGlab(ctx, cwd, "", "api", "projects/"+id)
	var project object
	if err == nil && json.Unmarshal([]byte(raw), &project) == nil {
		return str(project, "path_with_namespace")
	}
	return ""
}

func setGitLabSourceProject(pr *forgePull, project string) {
	pr.sourceProject = project
	pr.owner, _, _ = strings.Cut(project, "/")
}

func gitLabPullRecord(m object) (*forgePull, string) {
	sourcePath := gitLabProjectPath(asObject(m["source_project"]))
	targetPath := gitLabProjectPath(asObject(m["target_project"]))
	specified := sourcePath != "" && targetPath != ""
	cross := specified && !strings.EqualFold(sourcePath, targetPath)
	id := ""
	source, hasSource := m["source_project_id"].(float64)
	target, hasTarget := m["target_project_id"].(float64)
	if hasSource && hasTarget {
		specified = true
		cross = source != target
		if cross && sourcePath == "" {
			id = strconv.FormatFloat(source, 'f', -1, 64)
		}
	}
	state := strings.ToLower(str(m, "state"))
	if state != "closed" && state != "merged" {
		state = "open"
	}
	pr := &forgePull{sha: str(m, "sha"), updated: str(m, "updated_at"), draft: m["draft"] == true || m["work_in_progress"] == true, cross: cross, crossSpecified: specified, summary: object{"number": m["iid"], "title": m["title"], "url": m["web_url"], "baseBranch": m["target_branch"], "headBranch": m["source_branch"], "state": state}}
	setGitLabSourceProject(pr, sourcePath)
	return pr, id
}

type gitLabSourceLookup struct {
	id string
	pr *forgePull
}

// Keep the first-seen IDs in page order and reuse failed lookups across pages, too.
func resolveGitLabSources(ctx context.Context, cwd string, pending []gitLabSourceLookup, paths map[string]string) {
	var ids []string
	for _, lookup := range pending {
		if _, seen := paths[lookup.id]; !seen {
			ids = append(ids, lookup.id)
			paths[lookup.id] = ""
		}
	}
	resolved := make([]string, len(ids))
	var workers sync.WaitGroup
	jobs := make(chan int)
	for range min(len(ids), 8) {
		workers.Go(func() {
			for i := range jobs {
				resolved[i] = readGitLabProjectPath(ctx, cwd, ids[i])
			}
		})
	}
	for i := range ids {
		if ctx.Err() != nil {
			break
		}
		jobs <- i
	}
	close(jobs)
	workers.Wait()
	for i, id := range ids {
		paths[id] = resolved[i]
	}
	for _, lookup := range pending {
		setGitLabSourceProject(lookup.pr, paths[lookup.id])
	}
}

func gitLabBranchPulls(ctx context.Context, cwd, branch, state string, owned bool) ([]*forgePull, bool) {
	const limit = 100
	const maxBytes = 8_000_000
	var items []*forgePull
	paths := map[string]string{}
	pageSize := limit
	for page := 1; len(items) < limit; page++ {
		args := []string{"mr", "list", "--source-branch", branch}
		if state == "all" {
			args = append(args, "--all")
		}
		args = append(args, "--per-page", strconv.Itoa(pageSize))
		if page > 1 {
			args = append(args, "--page", strconv.Itoa(page))
		}
		args = append(args, "--output", "json")
		raw, truncated, err := runGlabLimited(ctx, cwd, "", maxBytes, args...)
		if err != nil {
			return nil, false
		}
		if truncated && pageSize > 1 {
			pageSize = max(1, pageSize/2)
			page = 0
			items = nil
			continue
		}
		raw = strings.Trim(raw, jsWhitespace)
		if raw == "" {
			break
		}
		var rows []any
		if truncated || json.Unmarshal([]byte(raw), &rows) != nil || rows == nil {
			return nil, false
		}
		var pending []gitLabSourceLookup
		for _, row := range rows {
			m, valid := decodeStoredShape(storageContracts.Roots["GitLabMergeRequest"], row, "")
			if !valid {
				continue
			}
			pr, id := gitLabPullRecord(asObject(m))
			if owned && id != "" {
				pending = append(pending, gitLabSourceLookup{id, pr})
			}
			items = append(items, pr)
		}
		resolveGitLabSources(ctx, cwd, pending, paths)
		if len(rows) < pageSize || page*pageSize >= limit {
			break
		}
	}
	return items[:min(limit, len(items))], true
}
