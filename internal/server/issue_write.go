package server

import (
	"context"
	"maps"
	"strings"
)

func (s *Server) issueWrite(ctx context.Context, method string, in object) (any, error) {
	r, writable, err := s.issueRoute(ctx, in)
	if err != nil {
		return nil, err
	}
	if !writable {
		return nil, &rpcFailure{object{"_tag": "IssueOperationError", "operation": method, "reason": "read-only", "detail": "This issue belongs to a repository outside the selected project and cannot be changed from here."}}
	}
	body := object{}
	for _, k := range []string{"title", "body", "labels", "assignees"} {
		if v, ok := in[k]; ok {
			body[k] = v
		}
	}
	if method == "update" && len(body) == 0 {
		return nil, &rpcFailure{object{"_tag": "IssueOperationError", "operation": method, "detail": "Nothing to change."}}
	}
	if method == "comment" && strings.Trim(rawString(body, "body"), jsWhitespace) == "" {
		return nil, &rpcFailure{object{"_tag": "IssueOperationError", "operation": method, "detail": "A comment needs some text."}}
	}
	if method != "create" {
		defer s.issueDetails.remove(r.issueCacheKey(rawString(in, "key")))
	}
	op := method
	if method == "react" {
		op = "setReaction"
	}
	if !validIssueRepository(r.route.repository) {
		return nil, issueTrackerError(method, op, "failed", "A repository was named that GitHub cannot address.", nil, 0)
	}
	switch method {
	case "react":
		return nil, r.reactToIssue(ctx, in)
	case "setState":
		return nil, r.setIssueState(ctx, in)
	}
	var retry float64
	opts := githubHTTPOptions{quota: githubQuotaReserve, retryAt: &retry, method: "POST"}
	path := "/repos/" + r.route.repository + "/issues"
	if method != "create" {
		key := rawString(in, "key")
		if _, err := r.verifyIssue(ctx, method, key); err != nil {
			return nil, err
		}
		path += "/" + key
		if method == "update" {
			opts.method = "PATCH"
		} else {
			path += "/comments"
			opts.statusOnly = true
		}
	}
	reply, f := r.apiValue(ctx, path, body, opts)
	if f != nil {
		if f.cause["_id"] != "Cause" {
			return nil, issueGitHubError(method, method, f, retry)
		}
		if method == "create" {
			return nil, unreadableIssueCreate(f.cause)
		}
		// Metadata is optional on a successful patch.
		return nil, nil
	}
	switch method {
	case "create":
		shape := storageContracts.Roots["GitHubCreatedIssue"]
		decoded, ok := decodeStoredShape(shape, reply, "")
		if !ok {
			message := (shapeErrorFormat{undefinedLabel: "undefined"}).failure(shape, reply, "").Error()
			return nil, unreadableIssueCreate(githubRestDecode(strings.TrimSuffix(message, "\n  at ")).cause)
		}
		row := asObject(decoded)
		key := jsJSON(row["number"])
		return object{"key": key, "displayKey": "#" + key, "url": row["html_url"]}, nil
	case "update":
		if !issueMetadataApplied(body, reply) {
			return nil, issueTrackerError(method, method, "failed", "GitHub did not apply the labels or assignees. Changing them needs triage access to the repository.", nil, 0)
		}
	}
	return nil, nil
}

func unreadableIssueCreate(cause object) error {
	return issueTrackerError("create", "create", "failed", "GitHub returned an unreadable create response.", cause, 0)
}

func (r githubDiscussionRequest) verifyIssue(ctx context.Context, method, key string) (object, error) {
	op := method
	if method == "react" {
		op = "setReaction"
	}
	vars, err := r.issueVariables(method, op, key)
	if err != nil {
		return nil, err
	}
	reply, err := r.issueGraphWrite(ctx, method, op, "IssueNodeId", vars)
	if err != nil {
		return nil, err
	}
	item := asObject(asObject(reply["repository"])["issue"])
	if item == nil {
		return nil, missingGitHubIssue(method, op)
	}
	return item, nil
}

func issueMetadataApplied(request object, reply any) bool {
	decoded, ok := decodeStoredShape(storageContracts.Roots["GitHubIssueMetadata"], reply, "")
	if !ok {
		return true
	}
	for _, field := range []string{"labels", "assignees"} {
		if values, ok := request[field].([]any); ok && !maps.Equal(issueNameSet(field, values), issueNameSet(field, arrayField(asObject(decoded), field))) {
			return false
		}
	}
	return true
}
func issueNameSet(field string, items []any) map[string]bool {
	names := make(map[string]bool, len(items))
	key := "login"
	if field == "labels" {
		key = "name"
	}
	for _, item := range items {
		name, ok := item.(string)
		if !ok {
			name = rawString(asObject(item), key)
		}
		names[strings.ToLower(strings.Trim(name, jsWhitespace))] = true
	}
	return names
}
