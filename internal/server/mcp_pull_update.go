package server

import (
	"context"
	"fmt"
	"maps"
	"strings"
)

func mcpUpdateNameIssues(key string, value any) []string {
	path := "\n  at [" + jsJSON(key) + "]"
	values, ok := value.([]any)
	if !ok {
		return []string{"Expected array | null" + path}
	}
	issues := mcpStringListIssues(key, values)
	if len(issues) == 0 {
		switch {
		case len(values) == 0:
			return []string{"Expected a value with a length of at least 1" + path}
		case len(values) > 25:
			return []string{"Expected a value with a length of at most 25" + path}
		}
	}
	return issues
}

func mcpStringListIssues(key string, values []any) []string {
	path := "\n  at [" + jsJSON(key) + "]"
	var issues []string
	for i, v := range values {
		text, ok := v.(string)
		if !ok {
			issues = append(issues, fmt.Sprintf("Expected string%s[%d]", path, i))
		} else if strings.Trim(text, jsWhitespace) == "" {
			issues = append(issues, fmt.Sprintf("Expected a non-blank string%s[%d]", path, i))
		}
	}
	return issues
}

func mcpUpdateNames(values []any) []any {
	names := make([]any, len(values))
	for i, value := range values {
		names[i] = strings.Trim(value.(string), jsWhitespace)
	}
	return names
}

func mcpUpdateEmpty(args object) bool {
	for _, k := range []string{"title", "body", "ready", "state", "addLabels", "removeLabels", "requestReviewers"} {
		if args[k] != nil {
			return false
		}
	}
	return true
}

func (s *Server) mcpUpdatePull(ctx context.Context, target mcpPullTarget, args object) object {
	write := func(operation string, fields object) error {
		maps.Copy(fields, target.ref)
		_, err := s.mutatePullDiscussion(ctx, operation, fields)
		return err
	}
	if args["title"] != nil || args["body"] != nil {
		fields := object{"body": args["body"]}
		if title, ok := args["title"].(string); ok {
			fields["title"] = strings.Trim(title, jsWhitespace)
		}
		if err := write("update", fields); err != nil {
			return mcpPullFailure(err)
		}
	}
	for _, k := range []string{"addLabels", "removeLabels"} {
		if labels := arrayField(args, k); labels != nil {
			if err := write("setLabels", object{"labels": mcpUpdateNames(labels), "applied": k == "addLabels"}); err != nil {
				return mcpPullFailure(err)
			}
		}
	}
	if names := arrayField(args, "requestReviewers"); names != nil {
		reviewers := make([]any, 0, len(names))
		for _, v := range names {
			name := strings.Trim(v.(string), jsWhitespace)
			query := maps.Clone(target.ref)
			query["query"] = name
			page, err := s.pullCandidates(ctx, "reviewerCandidates", query)
			if err != nil {
				return mcpPullFailure(err)
			}
			rows, _ := page["candidates"].([]object)
			var match object
			for _, row := range rows {
				if strings.EqualFold(str(row, "login"), name) || strings.EqualFold(str(row, "id"), name) {
					match = object{"id": row["id"], "kind": row["kind"]}
					break
				}
			}
			if match == nil {
				return mcpTextError("No reviewer named " + name + " can be requested on this PR.")
			}
			reviewers = append(reviewers, match)
		}
		if err := write("requestReviewers", object{"reviewers": reviewers, "requested": true}); err != nil {
			return mcpPullFailure(err)
		}
	}
	if ready, ok := args["ready"].(bool); ok {
		action := "draft"
		if ready {
			action = "ready"
		}
		if err := write("runAction", object{"action": action}); err != nil {
			return mcpPullFailure(err)
		}
	}
	if state := str(args, "state"); state != "" {
		action := "reopen"
		if state == "closed" {
			action = "close"
		}
		if err := write("runAction", object{"action": action}); err != nil {
			return mcpPullFailure(err)
		}
	}
	return mcpToolResult(orderedIdentityJSON(target.identity(), "host", "repository", "number", "url"))
}
