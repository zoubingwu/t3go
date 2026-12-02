package server

import (
	"context"
	"regexp"
	"strconv"
	"strings"
)

var issueRepoPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_.-]+$`)
var issueStatusRefused = regexp.MustCompile(`(?i)planningStatus|viewerCanSetStatus|\bstatus\b`)

type issueFailure struct {
	detail   string
	unusable bool
}

func (r githubDiscussionRequest) issueGraph(ctx context.Context, op, name string, vars object) (object, *githubFailure) {
	result, f := r.apiRequest(ctx, "", object{"operationName": name, "query": storageContracts.GraphDocuments[name], "variables": vars}, githubHTTPOptions{quota: githubQuotaOrdinary, typedGraphQL: true})
	if f != nil {
		return nil, f
	}
	v, ok := decodeStoredShape(storageContracts.Roots["GitHub"+name], result["data"], "")
	if !ok {
		return nil, githubGraphFailure(op, "DecodeError", "unexpected issue response")
	}
	return asObject(v), nil
}

func issueRequestFailure(op string, f *githubFailure) *issueFailure {
	switch f.cause["name"] {
	case "GitHubCliMissingError":
		return &issueFailure{"GitHub CLI is not installed.", true}
	case "GitHubNotSignedInError", "GitHubHostDisabledError", "GitHubApiAuthenticationError":
		return &issueFailure{"GitHub authentication is unavailable. Sign in and retry.", true}
	case "GitHubApiRateLimitError", "SourceControlRateLimitPausedError":
		return &issueFailure{detail: "GitHub API rate limit exceeded."}
	case "GitHubApiNotFoundError":
		return &issueFailure{detail: "GitHub could not find the requested issue."}
	case "~effect/graphql/GraphQLClientError":
		return &issueFailure{detail: "GitHub returned an unreadable " + op + " response."}
	default:
		return &issueFailure{detail: "The GitHub issue request failed."}
	}
}

func githubIssueSearchQuery(repo, viewer string, in object) string {
	terms := []string{"is:issue", "repo:" + repo}
	if state := str(in, "state"); state != "all" {
		terms = append(terms, "is:"+state)
	}
	switch in["involvement"] {
	case "assigned":
		terms = append(terms, "assignee:"+viewer)
	case "authored":
		terms = append(terms, "author:"+viewer)
	case "mentioned":
		terms = append(terms, "mentions:"+viewer)
	}
	escape := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	quote := func(v string) string { return `"` + escape.Replace(v) + `"` }
	for _, v := range arrayField(in, "labels") {
		if label, ok := v.(string); ok {
			terms = append(terms, "label:"+quote(label))
		}
	}
	if assignee, ok := in["assignee"].(string); ok {
		terms = append(terms, "assignee:"+quote(assignee))
	}
	sort := rawString(in, "sort")
	if sort == "" {
		sort = "updated"
	}
	terms = append(terms, "sort:"+sort+"-desc")
	for _, word := range strings.Fields(rawString(in, "query")) {
		terms = append(terms, quote(word))
	}
	return strings.Join(terms, " ")
}

func (r githubDiscussionRequest) searchIssues(ctx context.Context, in object, viewer string, cursor any) ([]object, any, *issueFailure) {
	scope := r.route.repository
	if !issueRepoPattern.MatchString(scope) || strings.HasSuffix(scope, "/.") || strings.HasSuffix(scope, "/..") {
		return nil, nil, &issueFailure{detail: "A repository was named that GitHub cannot address."}
	}
	limit := 50
	if n, ok := in["limit"].(float64); ok {
		limit = min(100, max(1, int(n)))
	}
	vars := object{"q": githubIssueSearchQuery(scope, viewer, in), "rows": limit}
	if cursor != nil {
		vars["cursor"] = cursor
	}
	name := "IssueSearch"
	if r.route.host == "github.com" {
		name = "IssueSearchWithStatus"
	}
	page, f := r.issueGraph(ctx, "listIssues", name, vars)
	if f != nil && name == "IssueSearchWithStatus" && f.cause["name"] == "GitHubApiResponseError" && issueStatusRefused.MatchString(f.detail) {
		page, f = r.issueGraph(ctx, "listIssues", "IssueSearch", vars)
	}
	if f != nil {
		return nil, nil, issueRequestFailure("listIssues", f)
	}
	var entries []object
	search := asObject(page["search"])
	for _, item := range arrayField(search, "nodes") {
		row := asObject(item)
		if row["__typename"] != "Issue" {
			continue
		}
		entry := githubIssueSummary(row)
		entry["tracker"], entry["host"], entry["scope"] = "github", r.route.host, scope
		entry["projectId"], entry["projectTitle"] = r.route.project["id"], r.route.project["title"]
		entries = append(entries, entry)
	}
	if p := asObject(search["pageInfo"]); p["hasNextPage"] == true {
		return entries, p["endCursor"], nil
	}
	return entries, nil, nil
}

func githubIssueState(row object) object {
	if status := asObject(row["status"]); status != nil {
		category := asObject(status["category"])
		state := object{"category": "open", "name": status["name"]}
		if category["state"] == "CLOSED" {
			state["category"] = "closed"
			if reason, ok := category["stateReason"].(string); ok && reason != "REOPENED" {
				state["closeReason"] = strings.ReplaceAll(strings.ToLower(reason), "_", "-")
			}
		}
		return state
	}
	if !strings.EqualFold(str(row, "state"), "CLOSED") {
		return object{"category": "open", "name": "Open"}
	}
	reason := strings.ToUpper(str(row, "stateReason"))
	names := map[string]string{"COMPLETED": "Completed", "NOT_PLANNED": "Not planned", "DUPLICATE": "Duplicate"}
	if name, ok := names[reason]; ok {
		return object{"category": "closed", "name": name, "closeReason": strings.ReplaceAll(strings.ToLower(reason), "_", "-")}
	}
	return object{"category": "closed", "name": "Closed"}
}

func githubIssueActor(row object) any {
	actor := asObject(githubActor(row))
	if actor == nil {
		return nil
	}
	delete(actor, "isBot")
	return actor
}

func githubIssueSummary(row object) object {
	n, _ := row["number"].(float64)
	key := strconv.FormatFloat(n, 'f', -1, 64)
	actors, labels := []any{}, []any{}
	for _, v := range arrayField(asObject(row["assignees"]), "nodes") {
		if actor := githubIssueActor(asObject(v)); actor != nil {
			actors = append(actors, actor)
		}
	}
	for _, v := range arrayField(asObject(row["labels"]), "nodes") {
		label := asObject(v)
		if n := githubText(label, "name"); n != nil {
			labels = append(labels, object{"name": n, "color": githubText(label, "color")})
		}
	}
	count, _ := asObject(row["comments"])["totalCount"].(float64)
	return object{"key": key, "displayKey": "#" + key, "title": row["title"], "url": row["url"], "state": githubIssueState(row), "author": githubIssueActor(asObject(row["author"])),
		"createdAt": row["createdAt"], "updatedAt": row["updatedAt"], "closedAt": githubText(row, "closedAt"), "assignees": actors, "labels": labels, "commentCount": max(0, count)}
}
