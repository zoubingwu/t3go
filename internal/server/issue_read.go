package server

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

func (s *Server) issueRoute(ctx context.Context, input object) (githubDiscussionRequest, bool, error) {
	groups, err := s.issueProjectRoutes(ctx, object{"projectId": input["projectId"]})
	if err != nil {
		return githubDiscussionRequest{}, false, err
	}
	host, scope := strings.ToLower(str(input, "host")), str(input, "scope")
	for _, group := range groups {
		if len(group) == 0 || input["tracker"] != "github" || host != "" && group[0].host != host {
			continue
		}
		route := group[0]
		writable := false
		for _, r := range group {
			if strings.EqualFold(r.repository, scope) {
				route, writable = r, true
				break
			}
		}
		route.repository = scope
		return githubDiscussionRequest{server: s, route: route}, writable, nil
	}
	return githubDiscussionRequest{}, false, &rpcFailure{object{"_tag": "IssueUnavailableError", "reason": "tracker-unsupported"}}
}

func issueTrackerError(method, op, reason, detail string, cause object, retry float64) error {
	tracker := namedCause("IssueTrackerError", "github failed in "+op+": "+detail, cause)
	if reason == "unauthenticated" || reason == "missing-tool" {
		if reason == "missing-tool" {
			reason = "tool-missing"
		}
		return &rpcFailure{object{"_tag": "IssueUnavailableError", "reason": reason, "tracker": "github", "cause": tracker}}
	}
	result := object{"_tag": "IssueOperationError", "operation": method, "detail": detail, "cause": tracker}
	if reason == "not-found" || reason == "rate-limited" {
		result["reason"] = reason
	}
	if retry > 0 {
		result["retryAt"] = retry
	}
	return &rpcFailure{result}
}

func issueGitHubError(method, op string, f *githubFailure, retry float64) error {
	why := issueRequestFailure(op, f)
	return issueTrackerError(method, op, why.reason, why.detail, f.cause, retry)
}

func missingGitHubIssue(method, op string) error {
	return issueTrackerError(method, op, "not-found", "GitHub could not find the requested issue.", nil, 0)
}

func (s *Server) issueReadRPC(ctx context.Context, method string, in object) (object, error) {
	request, _, err := s.issueRoute(ctx, in)
	if err != nil {
		return nil, err
	}
	op, query, codec := "getComments", "IssueComments", "IssueCommentsPage"
	opts := githubHTTPOptions{quota: githubQuotaOrdinary}
	if method == "candidates" {
		op, query, codec = "listCandidates", "IssueCandidates", "IssueCandidates"
		opts.quota = githubQuotaReserve
	}
	scope := request.route.repository
	if !validIssueRepository(scope) {
		return nil, issueTrackerError(method, op, "failed", "A repository was named that GitHub cannot address.", nil, 0)
	}
	vars := request.repositoryVariables()
	if method == "comments" {
		key := rawString(in, "key")
		n, ok := issueNumber(key)
		if !ok {
			return nil, missingGitHubIssue(method, op)
		}
		vars["number"], vars["cursor"] = n, in["cursor"]
	}
	var retry float64
	opts.retryAt = &retry
	reply, f := request.issueGraphRead(ctx, query, vars, opts)
	if f != nil {
		return nil, issueGitHubError(method, op, f, retry)
	}
	repo := asObject(reply["repository"])
	if repo == nil || method == "comments" && repo["issue"] == nil {
		return nil, missingGitHubIssue(method, op)
	}
	var out object
	if method == "candidates" {
		out = githubIssueCandidates(repo)
	} else {
		out = githubIssueComments(asObject(asObject(repo["issue"])["comments"]), rawString(asObject(reply["viewer"]), "login"))
	}
	shape := storageContracts.Roots[codec]
	if v, ok := decodeStoredShape(shape, out, ""); ok {
		return asObject(v), nil
	}
	return nil, fmt.Errorf("Failed to encode response for RPC %q: %w", "issues."+method, settingShapeError(shape, out, "[\"value\"]"))
}

func githubIssueCandidates(repo object) object {
	labels, users := asObject(repo["labels"]), asObject(repo["assignableUsers"])
	offered, assignees := []any{}, []any{}
	for _, raw := range arrayField(labels, "nodes") {
		if label := asObject(raw); label != nil {
			offered = append(offered, label)
		}
	}
	for _, raw := range arrayField(users, "nodes") {
		if actor := asObject(githubIssueActor(asObject(raw))); actor != nil {
			actor["id"] = actor["login"]
			assignees = append(assignees, actor)
		}
	}
	return object{"labels": offered, "assignees": assignees, "truncated": asObject(labels["pageInfo"])["hasNextPage"] == true || asObject(users["pageInfo"])["hasNextPage"] == true}
}

func githubIssueComments(comments object, viewer string) object {
	rows := []any{}
	for _, raw := range arrayField(comments, "nodes") {
		row := asObject(raw)
		if id := githubText(row, "id"); id != nil {
			rows = append(rows, object{"id": id, "author": githubIssueActor(asObject(row["author"])), "body": rawString(row, "body"), "createdAt": row["createdAt"], "url": githubText(row, "url"), "reactions": githubReactions(row, strings.ToLower(viewer))})
		}
	}
	var next any
	if info := asObject(comments["pageInfo"]); info["hasPreviousPage"] == true {
		next = info["startCursor"]
	}
	return object{"comments": rows, "nextCursor": next}
}

func issueNumber(key string) (int64, bool) {
	n, err := strconv.ParseInt(key, 10, 32)
	return n, err == nil && n > 0 && strconv.FormatInt(n, 10) == key
}
