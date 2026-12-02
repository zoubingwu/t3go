package server

import (
	"context"
	"strings"
)

func (r githubDiscussionRequest) issueVariables(method, op, key string) (object, error) {
	number, ok := issueNumber(key)
	if !ok {
		return nil, missingGitHubIssue(method, op)
	}
	vars := r.repositoryVariables()
	vars["number"] = number
	return vars, nil
}

func (r githubDiscussionRequest) issueGraphWrite(ctx context.Context, method, op, query string, vars object) (object, error) {
	var retry float64
	reply, f := r.issueGraphRead(ctx, query, vars, githubHTTPOptions{quota: githubQuotaReserve, retryAt: &retry})
	if f != nil {
		return nil, issueGitHubError(method, op, f, retry)
	}
	return reply, nil
}

func (r githubDiscussionRequest) reactToIssue(ctx context.Context, in object) error {
	const method, op = "react", "setReaction"
	key := rawString(in, "key")
	subject, comment := in["subjectId"].(string)
	if comment {
		vars, err := r.issueVariables(method, op, key)
		if err != nil {
			return err
		}
		vars["commentId"] = subject
		reply, err := r.issueGraphWrite(ctx, method, op, "IssueCommentScope", vars)
		if err != nil {
			return err
		}
		item := asObject(asObject(reply["repository"])["issue"])
		node := asObject(reply["node"])
		if item == nil || node["__typename"] != "IssueComment" || asObject(node["issue"])["id"] != item["id"] {
			return issueTrackerError(method, op, "failed", "The comment does not belong to the selected issue.", nil, 0)
		}
	} else {
		item, err := r.verifyIssue(ctx, method, key)
		if err != nil {
			return err
		}
		subject = rawString(item, "id")
	}
	mutation := "RemoveReaction"
	if in["reacted"] == true {
		mutation = "AddReaction"
	}
	content := strings.ToUpper(strings.ReplaceAll(str(in, "content"), "-", "_"))
	_, err := r.issueGraphWrite(ctx, method, op, mutation, object{"content": content, "subjectId": subject})
	return err
}

func (r githubDiscussionRequest) setIssueState(ctx context.Context, in object) error {
	const op = "setState"
	key := rawString(in, "key")
	current, err := r.verifyIssue(ctx, op, key)
	if err != nil {
		return err
	}
	state := rawString(in, "state")
	var selected object
	var retry float64
	if r.route.host == "github.com" {
		vars, _ := r.issueVariables(op, op, key)
		reply, f := r.issueGraphRead(ctx, "IssueStatuses", vars, githubHTTPOptions{quota: githubQuotaReserve, retryAt: &retry})
		if f != nil && !issueStatusesRefused(f) {
			return issueGitHubError(op, op, f, retry)
		}
		statuses := asObject(asObject(reply["repository"])["planningStatuses"])
		hasStatuses := false
		for _, v := range arrayField(statuses, "nodes") {
			status := asObject(v)
			if status == nil {
				continue
			}
			hasStatuses = true
			if status["name"] != state {
				continue
			}
			if asObject(status["category"])["key"] != "duplicate" {
				_, err := r.issueGraphWrite(ctx, op, op, "SetIssueStatus", object{"issueId": current["id"], "statusId": status["id"]})
				return err
			}
			selected = githubIssueState(object{"status": status})
			break
		}
		if hasStatuses && selected == nil {
			return issueTrackerError(op, op, "failed", "This repository has no \""+state+"\" issue status.", nil, 0)
		}
	}
	if selected == nil {
		reasons := map[string]string{"Open": "", "Completed": "completed", "Not planned": "not-planned", "Duplicate": "duplicate"}
		reason, ok := reasons[state]
		if !ok {
			return issueTrackerError(op, op, "failed", "A GitHub issue has no \""+state+"\" state.", nil, 0)
		}
		selected = object{"category": "open"}
		if reason != "" {
			selected = object{"category": "closed", "closeReason": reason}
		}
	}
	body := object{"state": selected["category"]}
	if reason, ok := selected["closeReason"].(string); ok {
		reason = strings.ReplaceAll(reason, "-", "_")
		if current["state"] == "CLOSED" && !strings.EqualFold(rawString(current, "stateReason"), reason) {
			return issueTrackerError(op, op, "failed", "GitHub cannot change why a closed issue was closed. Reopen it, then close it again.", nil, 0)
		}
		body["state_reason"] = reason
	}
	_, f := r.apiValue(ctx, "/repos/"+r.route.repository+"/issues/"+key, body, githubHTTPOptions{method: "PATCH", quota: githubQuotaReserve, statusOnly: true, retryAt: &retry})
	if f != nil {
		return issueGitHubError(op, op, f, retry)
	}
	return nil
}
