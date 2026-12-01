package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var diffPageNumber = regexp.MustCompile("^[1-9][0-9]{0,6}$")
var diffCommitSHA = regexp.MustCompile("(?i)^[0-9a-f]{7,64}$")

func (s *Server) pullDiffHTTP(w http.ResponseWriter, req *http.Request) {
	client, ok := s.require(w, req, "")
	if !ok || !mcpContentType(w, req, "application/json") {
		return
	}
	var body object
	if err := readSingleJSON(w, req, &body); err != nil {
		w.WriteHeader(400)
		return
	}
	v, ok := decodeStoredShape(storageContracts.Roots["PullRequestDiffInput"], body, "")
	if !ok {
		w.WriteHeader(400)
		return
	}
	if !s.requireScope(w, client, "orchestration:read") {
		return
	}
	result, err := s.pullDiff(req.Context(), asObject(v))
	if err != nil {
		var f *rpcFailure
		if errors.As(err, &f) {
			response(w, 503, f.value)
			return
		}
		w.WriteHeader(500)
		return
	}
	response(w, 200, result)
}

func (s *Server) pullDiff(ctx context.Context, input object) (object, error) {
	ref := maps.Clone(input)
	ref["repository"] = strings.ToLower(str(input, "repository"))
	route, err := s.resolvePullRoute(ctx, ref, false)
	if err != nil {
		return nil, err
	}
	r := githubDiscussionRequest{server: s, route: route, operation: "diff"}
	k, err := r.diffKey(ctx, input)
	if err != nil {
		return nil, err
	}
	return s.pullRevisions.diffs.serve(ctx, s.ctx, k, func(ctx context.Context) (object, error) { return r.diffSlice(ctx, input["number"], k) })
}

func (r githubDiscussionRequest) diffKey(ctx context.Context, input object) (pullDiffKey, error) {
	key, summary := r.memoryCacheKey(input)
	k := pullDiffKey{ref: key, host: strings.ToLower(str(input, "host")), cursor: str(input, "cursor"), path: str(input, "path"), commit: str(input, "commit")}
	if k.commit != "" {
		var err error
		k.commit, err = r.listedCommit(ctx, input, k.commit)
		if err != nil {
			return k, err
		}
	} else {
		k.updated = str(summary, "updatedAt")
	}
	return k, nil
}

func (r githubDiscussionRequest) listedCommit(ctx context.Context, input object, wanted string) (string, error) {
	operation := r.operation
	r.operation = "activity"
	activity, err := r.cachedActivity(ctx, input)
	if err != nil {
		return "", err
	}
	oid := ""
	if diffCommitSHA.MatchString(wanted) {
		for _, v := range arrayField(activity, "commits") {
			sha := str(asObject(v), "oid")
			if strings.HasPrefix(strings.ToLower(sha), strings.ToLower(wanted)) {
				if oid != "" {
					oid = ""
					break
				}
				oid = sha
			}
		}
	}
	if oid == "" {
		return "", &rpcFailure{object{"_tag": "PullRequestOperationError", "operation": operation, "reason": "not-found", "detail": "This commit is not part of the change request."}}
	}
	return oid, nil
}

func diffReadFailure(cause object) *githubFailure {
	const detail = "GitHub returned an unreadable getPullRequestDiff response."
	return &githubFailure{detail, namedCause("GitHubPullRequestReadError", detail, cause)}
}

func (r githubDiscussionRequest) diffBytes(ctx context.Context, path, accept string, limit int) (string, bool, *githubFailure) {
	read := githubRawRead{accept: accept, limit: limit}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	v, f := r.apiValue(ctx, path, nil, githubHTTPOptions{raw: &read, quota: githubQuotaOrdinary})
	raw, _ := v.(string)
	return raw, read.truncated, f
}

func (r githubDiscussionRequest) diffFilePage(ctx context.Context, base string, commit bool, page int) (object, *githubFailure) {
	path := base
	if !commit {
		path += "/files"
	}
	path += fmt.Sprintf("?per_page=30&page=%d", page)
	raw, truncated, f := r.diffBytes(ctx, path, "application/vnd.github+json", 8<<20)
	if f != nil {
		return nil, f
	}
	if truncated {
		return nil, diffReadFailure(namedCause("Error", fmt.Sprintf("Page %d of the changed files was too large to read.", page), nil))
	}
	var decoded any
	var problem string
	if json.Unmarshal([]byte(raw), &decoded) != nil {
		problem = "Expected a valid JSON string"
	}
	if commit && problem == "" {
		row := asObject(decoded)
		if row == nil {
			problem = "Expected object"
		} else {
			decoded = row["files"]
			if decoded == nil {
				decoded = []any{}
			}
		}
	}
	rows, ok := decoded.([]any)
	if !ok && problem == "" {
		problem = "Expected array"
		if commit {
			problem = "Expected array | null | undefined\n  at [\"files\"]"
		}
	}
	if problem != "" {
		return nil, diffReadFailure(githubRestDecode(problem).cause)
	}
	return diffPagePatch(rows, page), nil
}

func unifiedPatch(raw any) object {
	return object{"patch": raw, "truncated": false, "nextCursor": nil}
}

func (r githubDiscussionRequest) singleFileDiff(ctx context.Context, base, path string) (object, *githubFailure) {
	raw, over, f := r.diffBytes(ctx, base, "application/vnd.github.diff", 32<<20)
	if f != nil {
		return nil, f
	}
	if over {
		return nil, diffReadFailure(namedCause("Error", "The diff for "+path+" is too large to load.", nil))
	}
	section, ok := diffSection(raw, path)
	if !ok {
		return nil, diffReadFailure(namedCause("Error", "GitHub's diff does not include "+path+".", nil))
	}
	return unifiedPatch(section), nil
}

func (r githubDiscussionRequest) providerDiff(ctx context.Context, base string, k pullDiffKey) (object, *githubFailure) {
	commit := k.commit != ""
	if commit && !diffCommitSHA.MatchString(k.commit) {
		return nil, githubError("GitHubDiffCommitError", "The named commit was not a commit sha.")
	}
	if k.path != "" {
		return r.singleFileDiff(ctx, base, k.path)
	}
	if k.cursor != "" {
		if !diffPageNumber.MatchString(k.cursor) {
			return nil, githubError("GitHubDiffCursorError", "The diff cursor was not one this pull request handed out.")
		}
		page, _ := strconv.Atoi(k.cursor)
		return r.diffFilePage(ctx, base, commit, page)
	}
	if !commit {
		raw, over, f := r.diffBytes(ctx, base, "application/vnd.github.diff", 8<<20)
		if f == nil && !over {
			return unifiedPatch(raw), nil
		}
		if f != nil && f.cause["name"] != "GitHubApiResponseError" {
			return nil, f
		}
		if f != nil {
			page, err := r.diffFilePage(ctx, base, false, 1)
			if err != nil {
				return nil, f
			}
			return page, nil
		}
	}
	page, f := r.diffFilePage(ctx, base, commit, 1)
	if f == nil {
		page["withheldFilesReadable"] = true
		return page, nil
	}
	// A failed REST response while reading the first slice of a large PR takes
	// the same fallback as a refused full diff. Preserve the original error.
	if !commit && f.cause["name"] == "GitHubApiResponseError" {
		if retry, err := r.diffFilePage(ctx, base, false, 1); err == nil {
			return retry, nil
		}
	}
	return nil, f
}

func (r githubDiscussionRequest) diffSlice(ctx context.Context, number any, k pullDiffKey) (object, error) {
	if _, ok := r.server.github.quota.providerLease(r.providerKey(), false); !ok {
		return nil, githubPROperationError("diff", "getDiff", pausedGitHub(r.route.host))
	}
	base := githubRepoPath(r.repositoryVariables())
	if k.commit != "" {
		base += "/commits/" + k.commit
	} else {
		base += "/pulls/" + strconv.FormatInt(int64(number.(float64)), 10)
	}
	result, f := r.providerDiff(ctx, base, k)
	if f != nil {
		return nil, githubPROperationError("diff", "getDiff", f)
	}
	return result, nil
}
