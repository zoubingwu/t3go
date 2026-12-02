package server

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

func (r githubDiscussionRequest) issueCacheKey(key string) string {
	return strings.ToLower(r.route.host + " " + r.route.repository + " " + key)
}
func (s *Server) issueDetailRPC(ctx context.Context, in object) (object, error) {
	result, err := s.issueDetail(ctx, in)
	if err != nil {
		return nil, err
	}
	shape := storageContracts.Roots["IssueDetail"]
	if v, ok := decodeStoredShape(shape, result, ""); ok {
		return asObject(v), nil
	}
	return nil, fmt.Errorf("Failed to encode response for RPC %q: %w", "issues.detail", settingShapeError(shape, result, "[\"value\"]"))
}
func (s *Server) issueDetail(ctx context.Context, in object) (object, error) {
	r, writable, err := s.issueRoute(ctx, in)
	if err != nil {
		return nil, err
	}
	key := rawString(in, "key")
	cacheKey := r.issueCacheKey(key)
	if in["refresh"] == true {
		s.issueDetails.remove(cacheKey)
	}
	detail, err := s.issueDetails.get(ctx, cacheKey, 512, func() (object, time.Duration, error) {
		item, err := r.fetchIssueDetail(ctx, key)
		return item, 30 * time.Second, err
	})
	if err != nil {
		return nil, err
	}
	out := maps.Clone(detail)
	out["projectId"], out["projectTitle"] = r.route.project["id"], r.route.project["title"]
	out["tracker"], out["host"], out["scope"] = "github", r.route.host, r.route.repository
	out["capabilities"], out["writable"] = githubIssueCapabilities, writable
	return out, nil
}

func (r githubDiscussionRequest) fetchIssueDetail(ctx context.Context, key string) (object, error) {
	const method, op = "detail", "getIssue"
	if !validIssueRepository(r.route.repository) {
		return nil, issueTrackerError(method, op, "failed", "A repository was named that GitHub cannot address.", nil, 0)
	}
	vars, err := r.issueVariables(method, op, key)
	if err != nil {
		return nil, err
	}
	var retry float64
	opts := githubHTTPOptions{quota: githubQuotaOrdinary, retryAt: &retry}
	query := "IssueDetail"
	if r.route.host == "github.com" {
		query = "IssueDetailWithStatus"
	}
	reply, f := r.issueGraphRead(ctx, query, vars, opts)
	if query == "IssueDetailWithStatus" && issueStatusesRefused(f) {
		reply, f = r.issueGraphRead(ctx, "IssueDetail", vars, opts)
	}
	if f != nil {
		return nil, issueGitHubError(method, op, f, retry)
	}
	repo := asObject(reply["repository"])
	row := asObject(repo["issue"])
	if row == nil {
		return nil, missingGitHubIssue(method, op)
	}

	out := githubIssueSummary(row)
	viewer := githubText(asObject(reply["viewer"]), "login")
	login, _ := viewer.(string)
	out["body"], out["viewer"], out["reactions"] = row["body"], viewer, githubReactions(row, strings.ToLower(login))
	comments := githubIssueComments(asObject(row["comments"]), login)
	out["comments"], out["commentsCursor"] = comments["comments"], comments["nextCursor"]
	states := []any{}
	for _, v := range arrayField(asObject(repo["planningStatuses"]), "nodes") {
		if v != nil {
			states = append(states, githubIssueState(object{"status": v}))
		}
	}
	canSet := row["viewerCanClose"]
	if row["state"] == "CLOSED" {
		canSet = row["viewerCanReopen"]
	}
	if len(states) == 0 {
		states = append(states, githubIssueState(object{}))
		for _, reason := range []string{"COMPLETED", "NOT_PLANNED", "DUPLICATE"} {
			states = append(states, githubIssueState(object{"state": "CLOSED", "stateReason": reason}))
		}
	} else if can, ok := row["viewerCanSetStatus"].(bool); ok {
		canSet = can
	}
	triage := slices.Contains([]string{"ADMIN", "MAINTAIN", "WRITE", "TRIAGE"}, strings.ToUpper(str(repo, "viewerPermission")))
	out["states"], out["viewerPermissions"] = states, object{"setState": canSet, "edit": row["viewerCanUpdate"] != false, "comment": true, "labels": triage, "assignees": triage}

	closing := slices.Clone(arrayField(asObject(row["closedByPullRequestsReferences"]), "nodes"))
	err = r.moreIssueCollections(ctx, vars, row, func(field string, nodes []any) {
		if field == "closedByPullRequestsReferences" {
			closing = append(closing, nodes...)
			return
		}
		for _, v := range nodes {
			if v != nil {
				out[field] = append(arrayField(out, field), v)
			}
		}
	})
	if err != nil {
		return nil, err
	}
	out["linkedPullRequests"], out["events"] = issueTimeline(closing, arrayField(asObject(row["timelineItems"]), "nodes"))
	return out, nil
}

func (r githubDiscussionRequest) moreIssueCollections(ctx context.Context, vars, row object, add func(string, []any)) error {
	const op, method = "getIssue", "detail"
	fields := []struct{ field, cursor, include, missing string }{
		{"labels", "labelsCursor", "withLabels", "issue labels"},
		{"assignees", "assigneesCursor", "withAssignees", "issue assignees"},
		{"closedByPullRequestsReferences", "closingPullRequestsCursor", "withClosingPullRequests", "linked pull requests"},
	}
	seen := map[string]bool{}
	for {
		args := maps.Clone(vars)
		var cursors [3]string
		more := false
		for i, f := range fields {
			page := asObject(asObject(row[f.field])["pageInfo"])
			next := page["hasNextPage"] == true
			args[f.cursor], args[f.include] = nil, next
			if next {
				cursor, ok := page["endCursor"].(string)
				if !ok {
					return issueTrackerError(method, op, "failed", "GitHub did not return complete issue labels, assignees or linked pull requests.", nil, 0)
				}
				args[f.cursor], cursors[i], more = cursor, cursor, true
			}
		}
		if !more {
			return nil
		}
		key := strings.Join(cursors[:], " ")
		if seen[key] {
			return issueTrackerError(method, op, "failed", "GitHub did not return complete issue labels, assignees or linked pull requests.", nil, 0)
		}
		seen[key] = true
		var retry float64
		reply, failure := r.issueGraphRead(ctx, "IssueCollections", args, githubHTTPOptions{quota: githubQuotaOrdinary, retryAt: &retry})
		if failure != nil {
			return issueGitHubError(method, op, failure, retry)
		}
		next := asObject(asObject(reply["repository"])["issue"])
		if next == nil {
			return missingGitHubIssue(method, op)
		}
		for _, f := range fields {
			if args[f.include] != true {
				continue
			}
			connection := asObject(next[f.field])
			if connection == nil {
				return issueTrackerError(method, op, "failed", "GitHub did not return complete "+f.missing+".", nil, 0)
			}
			row[f.field] = connection
			add(f.field, arrayField(connection, "nodes"))
		}
	}
}
