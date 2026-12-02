package server

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
)

type githubComments struct {
	mu        sync.Mutex
	nodes     map[string]string
	order     []string
	refreshes pullRefreshFeed
}

func routeVerificationError() error {
	return &rpcFailure{object{"_tag": "PullRequestOperationError", "operation": "routeIdentity", "detail": "The signed-in account could not be verified before starting the operation."}}
}

func (s *Server) repositoryToken(ctx context.Context, r githubProjectRoute) (string, *githubFailure) {
	coverage := s.githubCoverageFor(ctx, r.host)
	if !coverage.unknown && coverage.reach(r.repository) == "covered" {
		return s.githubToken(ctx, r.host)
	}
	saved, account, f := s.githubSettingsCredential(ctx, r.host)
	if f == nil && saved != "" {
		return saved, nil
	}
	if f == nil {
		if p, err := s.githubPersonalToken(ctx, r.host, account); err == nil {
			return p, nil
		}
	}
	return s.githubToken(ctx, r.host)
}

func (s *Server) verifyPullAccount(ctx context.Context, r githubProjectRoute, p object) (string, error) {
	if !strings.EqualFold(r.host, str(p, "host")) {
		return "", routeVerificationError()
	}
	token, f := s.repositoryToken(ctx, r)
	if f != nil {
		return "", routeVerificationError()
	}
	id, err := s.routingIdentityWithToken(ctx, r.host, token)
	if err != nil || id.accountID != str(p, "expectedAccountId") {
		return "", routeVerificationError()
	}
	return token, nil
}

func prGraphReadError(operation, query, phase, detail string) *githubFailure {
	message := "GitHub returned an unreadable " + operation + " response."
	return &githubFailure{message, namedCause("GitHubPullRequestReadError", message, githubGraphFailure(query, phase, detail).cause)}
}

type githubDiscussionRequest struct {
	opened         bool // The client explicitly opened this PR in its panel.
	knownRuns      *knownWorkflowRuns
	detailProvider string
	server         *Server
	route          githubProjectRoute
	pinned         string
	operation      string
}

func (r githubDiscussionRequest) detailOperation() string {
	if r.detailProvider != "" {
		return r.detailProvider
	}
	if r.operation == "checks" {
		return "getChangeRequestChecks"
	}
	return "getChangeRequest"
}

func (r githubDiscussionRequest) detailQuota() githubQuotaUse {
	if r.opened || r.detailProvider != "" {
		return githubQuotaReserve
	}
	return githubQuotaOrdinary
}

func (r githubDiscussionRequest) providerOperation() string {
	if r.operation == "update" {
		return "updateChangeRequest"
	}
	return r.operation
}

func (r githubDiscussionRequest) graph(ctx context.Context, name string, vars object) (object, error) {
	operation, providerOp := r.operation, r.providerOperation()
	switch r.operation {
	case "setFilesViewed":
		operation = "setPullRequestFilesViewed"
	case "update":
		operation = "updatePullRequest"
	case "comment":
		operation = "commentOnPullRequest"
	case "replyToThread":
		operation = "replyToReviewThread"
	case "setThreadResolution":
		operation = "setReviewThreadResolution"
	}
	quota := githubQuotaReserve
	switch name {
	case "PullRequestBranchToDelete", "PullRequestSourceBranch", "DeletePullRequestBranch":
		operation = "deletePullRequestBranch"
	case "PullRequestPreview":
		operation, providerOp, quota = "getPullRequestPreview", "getChangeRequestPreview", githubQuotaOrdinary
	case "PullRequestActivity", "PullRequestCommitStats":
		operation, providerOp, quota = "getPullRequestActivity", activityProvider, r.detailQuota()
	case "ReviewThreadPages", "ReviewDismissals":
		operation, providerOp, quota = "listReviewThreadComments", activityProvider, r.detailQuota()
	case "ReviewThreadComments":
		operation, providerOp, quota = "getReviewThreadComments", "getReviewThreadComments", githubQuotaOrdinary
	case "PullRequestFilesViewed":
		operation, providerOp, quota = "getPullRequestFilesViewed", "getFilesViewed", githubQuotaOrdinary
	case "PullRequestFileStats":
		operation, providerOp, quota = "getPullRequestFileStats", "getFileStats", githubQuotaOrdinary
	case "ReviewerCandidates", "LabelCandidates":
		operation, providerOp = "list"+name, "list"+name
	case "ViewerPermissions":
		operation, providerOp = "getViewerAccess", "getViewerPermissions"
	case "PullRequestCheckContexts":
		operation, providerOp, quota = "getPullRequestDetail", r.detailOperation(), r.detailQuota()
	case "PullRequestHeads":
		operation, providerOp = "listWorkflowRunsRequiringApproval", r.detailOperation()
	}
	if number, present := vars["number"]; present {
		shape := storageContracts.Roots["GitHubInt"]
		if _, valid := decodeStoredShape(shape, number, ""); !valid {
			message := settingShapeError(shape, number, "[\"number\"]").Error()
			return nil, githubPROperationError(r.operation, providerOp, prGraphReadError(operation, name, "EncodeError", message))
		}
	}
	body := object{"operationName": name, "query": storageContracts.GraphDocuments[name], "variables": vars}
	result, f := r.apiRequest(ctx, "", body, githubHTTPOptions{quota: quota, typedGraphQL: true})

	return r.decodeGraph(name, operation, providerOp, result, f)
}

func (r githubDiscussionRequest) decodeGraph(name, operation, providerOp string, result object, f *githubFailure) (object, error) {
	if f != nil {
		if f.cause["name"] == "~effect/graphql/GraphQLClientError" {
			message := "GitHub returned an unreadable " + operation + " response."
			f = &githubFailure{message, namedCause("GitHubPullRequestReadError", message, f.cause)}
		}
		return nil, githubPROperationError(r.operation, providerOp, f)
	}
	shape := storageContracts.Roots["GitHub"+name]
	decoded, ok := decodeStoredShape(shape, result["data"], "")
	if !ok {
		detail := settingShapeError(shape, result["data"], "").Error()
		return nil, githubPROperationError(r.operation, providerOp, prGraphReadError(operation, name, "DecodeError", detail))
	}
	return asObject(decoded), nil
}

func (r githubDiscussionRequest) providerKey() string {
	scope := ""
	if r.pinned != "" {
		scope = githubTokenScope(r.pinned)
	}
	return r.route.host + "\x00" + scope
}
func (r githubDiscussionRequest) apiRequest(ctx context.Context, path string, body object, opts githubHTTPOptions) (object, *githubFailure) {
	raw, f := r.apiValue(ctx, path, body, opts)
	return asObject(raw), f
}

func (r githubDiscussionRequest) apiValue(ctx context.Context, path string, body object, opts githubHTTPOptions) (any, *githubFailure) {
	token := r.pinned
	var f *githubFailure
	app := false
	if token == "" {
		token, app, f = r.server.githubSelectedToken(ctx, r.route.host)
		if f != nil {
			return nil, f
		}
	}
	var status int
	if opts.status == nil {
		opts.status = &status
	}
	send := func(t string) (any, *githubFailure) {
		raw, fail := r.server.githubSend(ctx, r.route.host, t, path, body, opts)
		result := asObject(raw)
		if fail == nil && opts.typedGraphQL {
			fail = githubGraphErrors(arrayField(result, "errors"))
		}
		return raw, fail
	}
	key := r.providerKey()
	q := &r.server.github.quota
	lease, _ := q.providerLease(key, true)
	var retryAt float64
	if opts.retryAt == nil {
		opts.retryAt = &retryAt
	}
	result, f := send(token)
	withheld := slices.ContainsFunc(arrayField(asObject(result), "errors"), func(v any) bool { kind := str(asObject(v), "type"); return kind == "NOT_FOUND" || kind == "FORBIDDEN" })
	if app && f != nil && (withheld || f.cause["name"] == "GitHubApiNotFoundError" || *opts.status == 403 && strings.Contains(strings.ToLower(f.detail), "not accessible by integration")) {
		personal, account, err := r.server.githubSettingsCredential(ctx, r.route.host)
		if personal == "" && err == nil {
			personal, err = r.server.githubPersonalToken(ctx, r.route.host, account)
		}
		if err == nil {
			result, f = send(personal)
		}
	}
	if !opts.internalRead {
		q.providerResult(key, lease, workflowRateFailure(f), f == nil, *opts.retryAt)
	}
	return result, f
}

func (c *githubComments) node(key string, add *string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	old, ok := c.nodes[key]
	if !ok && add == nil {
		return "", false
	}
	if ok {
		index := slices.Index(c.order, key)
		c.order = slices.Delete(c.order, index, index+1)
	} else if len(c.order) >= 128 {
		delete(c.nodes, c.order[0])
		c.order = c.order[1:]
	}
	if add != nil {
		if c.nodes == nil {
			c.nodes = map[string]string{}
		}
		c.nodes[key] = *add
		old = *add
	}
	c.order = append(c.order, key)
	return old, true
}

func (r githubDiscussionRequest) nodeID(ctx context.Context, vars object) (string, error) {
	cache := &r.server.github.comments
	key := fmt.Sprintf("%s %s/%s %v", r.route.host, vars["owner"], vars["name"], vars["number"])
	if id, ok := cache.node(key, nil); ok {
		return id, nil
	}
	result, err := r.graph(ctx, "PullRequestNodeId", vars)
	if err != nil {
		return "", err
	}
	id, ok := asObject(asObject(result["repository"])["pullRequest"])["id"].(string)
	if !ok {
		return "", githubPROperationError(r.operation, r.providerOperation(), commentNotFound())
	}
	cache.node(key, &id)
	return id, nil
}

func commentNotFound() *githubFailure {
	return githubError("GitHubApiNotFoundError", "GitHub could not find the requested resource, or the credential cannot see it.")
}

func (s *Server) pullRequestReader(ctx context.Context, operation string, p object) (githubDiscussionRequest, error) {
	r, err := s.resolvePullRoute(ctx, p, false)
	_, pin := p["expectedAccountId"].(string)
	if err != nil {
		if pin {
			return githubDiscussionRequest{}, routeVerificationError()
		}
		return githubDiscussionRequest{}, err
	}
	req := githubDiscussionRequest{server: s, route: r, operation: operation}
	if pin {
		req.pinned, err = s.verifyPullAccount(ctx, r, p)
		if err != nil {
			return githubDiscussionRequest{}, err
		}
		// The project may disappear or move while GitHub verifies the account.
		r, err = s.resolvePullRoute(ctx, p, false)
		if err != nil {
			return githubDiscussionRequest{}, err
		}
		req.route = r
	}
	return req, nil
}

func (s *Server) mutatePullDiscussion(ctx context.Context, operation string, p object) (any, error) {
	req, err := s.pullRequestReader(ctx, operation, p)
	if err != nil {
		return nil, err
	}
	r := req.route
	scope := pullRefScope(r, p["number"])
	s.invalidatePullScope(scope)
	if operation == "runAction" {
		pr, err := req.runAction(ctx, p)
		s.invalidatePullScope(scope)
		if ctx.Err() == nil {
			s.afterPullMutation()
		}
		if err != nil {
			return nil, err
		}
		if p["action"] == "merge" {
			req.confirmMerge(ctx, p, pr)
		}
		if p["replyWithSummary"] == true && pr != nil {
			return pr, nil
		}
		return nil, nil
	}
	err = req.mutate(ctx, p)
	s.invalidatePullScope(scope)
	if err == nil {
		s.afterPullMutation()
	}
	return nil, err
}
