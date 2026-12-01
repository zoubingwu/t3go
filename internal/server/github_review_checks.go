package server

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"
)

type readCacheEntry struct {
	value         string
	body          object
	expires, used time.Time
}

type readCacheEntries struct {
	mu      sync.Mutex
	entries map[string]readCacheEntry
}

func (c *readCacheEntries) get(key string) string {
	return c.entry(key).value
}
func (c *readCacheEntries) entry(key string) readCacheEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	item, ok := c.entries[key]
	if !ok || time.Now().After(item.expires) {
		delete(c.entries, key)
		return readCacheEntry{}
	}
	item.used = time.Now()
	c.entries[key] = item
	return item
}

func (c *readCacheEntries) put(key, value string, ttl time.Duration) {
	c.putBody(key, value, nil, ttl)
}

func (c *readCacheEntries) putBody(key, value string, body object, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if value == "" {
		delete(c.entries, key)
		return
	}
	if c.entries == nil {
		c.entries = make(map[string]readCacheEntry)
	}
	if _, ok := c.entries[key]; !ok && len(c.entries) >= 512 {
		var oldest string
		for k, item := range c.entries {
			if oldest == "" || item.used.Before(c.entries[oldest].used) {
				oldest = k
			}
		}
		delete(c.entries, oldest)
	}
	now := time.Now()
	c.entries[key] = readCacheEntry{value: value, body: body, expires: now.Add(ttl), used: now}
}

func (r githubDiscussionRequest) credential(ctx context.Context) (string, *githubFailure) {
	if r.pinned != "" {
		return r.pinned, nil
	}
	return r.server.githubToken(ctx, r.route.host)
}

// Only a missing comparison and a withheld requested reviewer permit partial results or a retry.
func reviewCoreErrors(errs []any) (missing, refused bool) {
	if len(errs) == 0 {
		return false, false
	}
	for _, entry := range errs {
		e := asObject(entry)
		path := arrayField(e, "path")
		if e["type"] == "NOT_FOUND" && slices.Equal(path, []any{"repository", "pullRequest", "baseRef", "compare"}) {
			continue
		}
		if e["type"] == "FORBIDDEN" && len(path) == 6 && slices.Equal(path[:4], []any{"repository", "pullRequest", "reviewRequests", "nodes"}) && path[5] == "requestedReviewer" {
			if index, ok := path[4].(float64); ok && safeInteger(index) && index >= 0 {
				refused = true
				continue
			}
		}
		return false, false
	}
	return !refused, refused
}

func (r githubDiscussionRequest) readReviewCore(ctx context.Context, vars object) (object, error) {
	return r.readRequestedReviewers(ctx, vars, "PullRequestCore", "getPullRequestDetail", r.detailOperation())
}

func (r githubDiscussionRequest) readRequestedReviewers(ctx context.Context, vars object, name, operation, providerOp string) (object, error) {
	shape := storageContracts.Roots["GitHubInt"]
	if _, ok := decodeStoredShape(shape, vars["number"], ""); !ok {
		message := settingShapeError(shape, vars["number"], "[\"number\"]").Error()
		return nil, githubPROperationError(r.operation, providerOp, prGraphReadError(operation, name, "EncodeError", message))
	}
	token, f := r.credential(ctx)
	if f != nil {
		return nil, githubPROperationError(r.operation, providerOp, f)
	}
	key := githubTokenScope(token) + "\x00" + r.route.host + "\x00" + strings.ToLower(r.route.repository) + "\x00" + jsJSON(vars["number"])
	cache := &r.server.github.refusedReviewers
	if cache.get(key) != "" {
		vars["requestedReviewers"] = 0
	}
	body := object{"operationName": name, "query": storageContracts.GraphDocuments[name], "variables": vars}
	for {
		var status int
		result, f := r.apiRequest(ctx, "", body, githubHTTPOptions{typedGraphQL: true, quota: r.detailQuota(), status: &status})
		if status == 200 && f != nil {
			missing, refused := reviewCoreErrors(arrayField(result, "errors"))
			if missing && name == "PullRequestCore" {
				if data, ok := decodeStoredShape(storageContracts.Roots["GitHub"+name], result["data"], ""); ok {
					return asObject(data), nil
				}
			}
			if (refused || missing && name != "PullRequestCore") && vars["requestedReviewers"] != 0 {
				cache.put(key, "refused", 10*time.Minute)
				vars["requestedReviewers"] = 0
				continue
			}
		}
		return r.decodeGraph(name, operation, providerOp, result, f)
	}
}

func workflowRateFailure(f *githubFailure) bool {
	return f != nil && (f.cause["name"] == "GitHubApiRateLimitError" || f.cause["name"] == "SourceControlRateLimitPausedError")
}

func (r githubDiscussionRequest) unfinishedRuns(ctx context.Context, path string) ([]object, error) {
	token, f := r.credential(ctx)
	if f != nil {
		return nil, nil
	}
	cache := &r.server.github.workflowEtags
	key := githubTokenScope(token) + "\x00" + r.route.host + "\x00" + path
	previous := cache.entry(key)
	var status int
	var etag string
	q, providerKey := &r.server.github.quota, r.providerKey()
	lease, _ := q.providerLease(providerKey, true)
	var retryAt float64
	quota := githubQuotaOrdinary
	if r.opened {
		quota = githubQuotaReserve
	}
	value, f := r.server.githubSend(ctx, r.route.host, token, path, nil, githubHTTPOptions{quota: quota, ifNoneMatch: previous.value, status: &status, etag: &etag, retryAt: &retryAt})
	q.providerResult(providerKey, lease, workflowRateFailure(f), false, retryAt)
	if workflowRateFailure(f) {
		return nil, githubPROperationError(r.operation, r.detailOperation(), f)
	}
	if f != nil {
		return nil, nil
	}
	body := asObject(value)
	if status == 304 {
		body, etag = previous.body, previous.value
	} else if !validWorkflowPage(body) {
		return nil, nil
	}
	cache.putBody(key, etag, body, time.Hour)
	var runs []object
	for _, raw := range arrayField(body, "workflow_runs") {
		run := asObject(raw)
		switch run["status"] {
		case "requested", "queued", "pending", "waiting", "in_progress":
			runs = append(runs, run)
		}
	}
	return runs, nil
}

func validWorkflowPage(result object) bool {
	_, ok := decodeStoredShape(storageContracts.Roots["GitHubWorkflowRuns"], result, "")
	return ok
}

func reviewParallel(ctx context.Context, a, b func(context.Context) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ch := make(chan error, 2)
	go func() { ch <- a(ctx) }()
	go func() { ch <- b(ctx) }()
	first := <-ch
	if first != nil {
		cancel()
		<-ch
		return first
	}
	return <-ch
}

type pullWorkflowChecks struct {
	unfinished, approvals []object
	unavailable           bool
}

func (r githubDiscussionRequest) reviewWorkflows(ctx context.Context, ref, pr object) (pullWorkflowChecks, error) {
	var w pullWorkflowChecks
	if githubPullState(pr) != "open" {
		return w, nil
	}
	head := workflowHeadOf(pr)
	if head.sha == "" {
		w.unavailable = true
		return w, nil
	}
	unfinished := func(ctx context.Context) error {
		var err error
		w.unfinished, err = r.unfinishedRuns(ctx, githubRepoPath(ref)+"/actions/runs?head_sha="+formEncode(head.sha)+"&per_page=100")
		return err
	}
	approvals := func(ctx context.Context) error {
		if head.owner == "" {
			w.unavailable = true
			return nil
		}
		var err error
		w.approvals, err = r.approvalRuns(ctx, ref, head)
		if err == nil {
			return nil
		}
		var rpc *rpcFailure
		if errors.As(err, &rpc) {
			cause := asObject(asObject(rpc.value["cause"])["cause"])
			if cause["name"] == "GitHubApiRateLimitError" || cause["name"] == "SourceControlRateLimitPausedError" {
				return err
			}
		}
		w.unavailable = true
		return nil
	}
	err := reviewParallel(ctx, approvals, unfinished)
	return w, err
}
