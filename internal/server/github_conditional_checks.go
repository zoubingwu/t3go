package server

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
)

type knownWorkflowRuns struct {
	sha  string
	rows []any
}
type checkRESTResponse struct{ next, truncated bool }
type checkValidator struct {
	etag string
	body object
	next bool
}
type checkValidators struct {
	gate     chan struct{}
	disabled bool
	pages    map[string]checkValidator
	head     string
	value    object
	readAt   time.Time
}

var checkHeadSHA = regexp.MustCompile(`^[a-f0-9]{40,64}$`)

func positiveRepoID(repo any) bool {
	n, ok := asObject(repo)["id"].(float64)
	return ok && safeInteger(n) && n > 0
}

func conditionalHead(data object) string {
	head := asObject(data["head"])
	sha := rawString(head, "sha")
	repo, present := head["repo"]
	if !checkHeadSHA.MatchString(sha) || !present || repo != nil && !positiveRepoID(repo) || !positiveRepoID(asObject(data["base"])["repo"]) {
		return ""
	}
	return sha
}

func (r githubDiscussionRequest) checksStatusError(status int) error {
	return githubPROperationError("checks", r.detailOperation(), githubError("GitHubApiResponseError", fmt.Sprintf("GitHub returned HTTP %d.", status)))
}

// The server caches a validator for each page. Paged reads in different
// collections can proceed independently while one caller owns the PR's gate.
func (r githubDiscussionRequest) validateCheckPage(ctx context.Context, path string, previous checkValidator) (page checkValidator, status int, fallback bool, err error) {
	var metadata checkRESTResponse
	var etag string
	body, f := r.apiRequest(ctx, path, nil, githubHTTPOptions{quota: githubQuotaOrdinary, etag: &etag, status: &status, ifNoneMatch: previous.etag, conditional: &metadata})
	if f != nil {
		if ctx.Err() != nil {
			return page, status, false, ctx.Err()
		}
		switch f.cause["name"] {
		case "GitHubApiNotFoundError", "GitHubApiResponseError":
			return page, status, true, nil
		default:
			return page, status, false, githubPROperationError("checks", r.detailOperation(), f)
		}
	}
	if status == 304 && previous.etag != "" {
		return previous, status, false, nil
	}
	if status != 200 || metadata.truncated {
		return page, status, false, r.checksStatusError(status)
	}
	return checkValidator{etag, body, metadata.next}, status, false, nil
}

func (r githubDiscussionRequest) readChecks(ctx context.Context, number any) (object, error) {
	at := float64(time.Now().UnixMilli())
	fresh := func(ctx context.Context) (object, string, error) {
		repo, checks, err := r.coreChecks(ctx, number)
		if err != nil {
			return nil, "", err
		}
		return checks, str(asObject(repo["pullRequest"]), "headRefOid"), nil
	}
	if r.pinned == "" {
		checks, _, err := fresh(ctx)
		return checks, err
	}
	key := strings.Join([]string{r.providerKey(), r.route.repository, jsJSON(number)}, "\x00")
	entry, err := r.server.github.checkValidators.get(ctx, key, 128, func() (*checkValidators, time.Duration, error) {
		return &checkValidators{gate: make(chan struct{}, 1), pages: map[string]checkValidator{}}, 30 * time.Minute, nil
	})
	if err != nil {
		return nil, err
	}
	select {
	case entry.gate <- struct{}{}:
		defer func() { <-entry.gate }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	fallback := func() (object, error) {
		checks, _, err := fresh(ctx)
		if err == nil {
			checks["observedAt"] = at
		}
		return checks, err
	}
	if entry.disabled {
		return fallback()
	}
	root := "/repos/" + r.route.repository
	path := root + "/pulls/" + jsJSON(number)
	page, status, unavailable, err := r.validateCheckPage(ctx, path, entry.pages[path])
	if err != nil {
		return nil, err
	}
	if unavailable {
		entry.disabled = slices.Contains([]int{404, 405, 501}, status)
		entry.value = nil
		return fallback()
	}
	if status == 200 {
		entry.value = nil
		sha := conditionalHead(page.body)
		if sha == "" {
			return nil, r.checksStatusError(status)
		}
		if sha != entry.head {
			clear(entry.pages)
		}
		entry.head = sha
		entry.pages[path] = page
	}
	runPath := root + "/actions/runs?head_sha=" + entry.head + "&event=pull_request"
	endpoints := []string{root + "/commits/" + entry.head + "/check-runs?filter=all", root + "/commits/" + entry.head + "/status", runPath}
	readCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	ch := make(chan checkPageGroup, len(endpoints))
	for _, endpoint := range endpoints {
		go func() { ch <- r.readCheckPages(readCtx, endpoint, entry.pages, entry.head, endpoint == runPath) }()
	}
	results := make([]checkPageGroup, 0, len(endpoints))
	var stopped bool
	for range endpoints {
		res := <-ch
		results = append(results, res)
		if !stopped && (res.fallback || res.err != nil) {
			stopped, unavailable, err = true, res.fallback, res.err
			cancel()
		}
	}
	for _, res := range results {
		maps.Copy(entry.pages, res.pages)
		if res.known != nil {
			r.knownRuns = res.known
		}
		entry.disabled = entry.disabled || res.disabled
		if res.changed || res.fallback {
			entry.value = nil
		}
	}
	if err != nil {
		return nil, err
	}
	if unavailable {
		r.knownRuns = nil
		return fallback()
	}
	if entry.value != nil && time.Since(entry.readAt) < 5*time.Minute {
		v := maps.Clone(entry.value)
		v["observedAt"] = at
		return v, nil
	}
	readAt := time.Now()
	v, sha, err := fresh(ctx)
	if err != nil {
		return nil, err
	}
	v["observedAt"] = at
	entry.value = nil
	if _, ok := v["workflowApprovalsRequired"]; ok && sha == entry.head {
		entry.value = v
	}
	entry.readAt = readAt
	return v, nil
}

type checkPageGroup struct {
	pages                       map[string]checkValidator
	changed, fallback, disabled bool
	known                       *knownWorkflowRuns
	err                         error
}

func (r githubDiscussionRequest) readCheckPages(ctx context.Context, endpoint string, prior map[string]checkValidator, sha string, workflows bool) checkPageGroup {
	result := checkPageGroup{pages: map[string]checkValidator{}}
	if workflows {
		result.known = &knownWorkflowRuns{sha: sha}
	}
	sep := "?"
	if strings.Contains(endpoint, "?") {
		sep = "&"
	}
	for n := 1; n <= 100; n++ {
		path := fmt.Sprintf("%s%sper_page=100&page=%d", endpoint, sep, n)
		page, status, unavailable, err := r.validateCheckPage(ctx, path, prior[path])
		if err != nil {
			result.err = err
			return result
		}
		if unavailable {
			result.fallback = true
			result.disabled = slices.Contains([]int{404, 405, 501}, status)
			return result
		}
		result.changed = result.changed || status == 200
		result.pages[path] = page
		if result.known != nil {
			if _, ok := decodeStoredShape(storageContracts.Roots["GitHubConditionalRuns"], page.body, ""); ok {
				result.known.rows = append(result.known.rows, arrayField(page.body, "workflow_runs")...)
			} else {
				result.known = nil
			}
		}
		if !page.next {
			return result
		}
	}
	result.err = r.checksStatusError(200)
	return result
}
