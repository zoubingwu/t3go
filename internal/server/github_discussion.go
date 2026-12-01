package server

import (
	"context"
	"strings"
)

func (r githubDiscussionRequest) repositoryVariables() object {
	parts := strings.FieldsFunc(strings.TrimSpace(r.route.repository), func(c rune) bool { return c == '/' })
	owner, name := "", ""
	if len(parts) > 0 {
		name = parts[len(parts)-1]
	}
	if len(parts) > 1 {
		owner = parts[len(parts)-2]
	}
	return object{"owner": owner, "name": name}
}

func (r githubDiscussionRequest) variables(number any) object {
	vars := r.repositoryVariables()
	vars["number"] = number
	return vars
}

func (r githubDiscussionRequest) refused(detail string) error {
	return &rpcFailure{object{"_tag": "PullRequestOperationError", "operation": r.operation, "detail": detail}}
}

func (r githubDiscussionRequest) viewerRepository(ctx context.Context, ref object) (object, error) {
	result, err := r.graph(ctx, "ViewerPermissions", ref)
	if err != nil {
		return nil, err
	}
	repo := asObject(result["repository"])
	if repo == nil {
		return nil, githubPROperationError(r.operation, "getViewerPermissions", commentNotFound())
	}
	return repo, nil
}

func (r githubDiscussionRequest) checkViewer(ctx context.Context, ref object) error {
	repo, err := r.viewerRepository(ctx, ref)
	if err != nil {
		return err
	}
	if r.operation == "setThreadResolution" && asObject(repo["pullRequest"])["viewerDidAuthor"] != true && repo["viewerPermission"] != nil {
		if !githubWritePermission(repo["viewerPermission"]) {
			return r.refused("You need write access on this repository, or to have opened this change request, to resolve a review conversation.")
		}
	}
	return nil
}

func (r githubDiscussionRequest) checkSubject(ctx context.Context, ref object, id string) error {
	ref["subjectId"] = id
	result, err := r.graph(ctx, "PullRequestSubject", ref)
	if err != nil {
		return err
	}
	expected := asObject(asObject(result["repository"])["pullRequest"])["id"]
	node := asObject(result["node"])
	parent := node
	switch node["__typename"] {
	case "IssueComment":
		parent = asObject(node["pullRequest"])
	case "PullRequestReviewComment":
		parent = asObject(node["reviewCommentPullRequest"])
	case "PullRequestReview":
		parent = asObject(node["reviewPullRequest"])
	case "PullRequestReviewThread":
		parent = asObject(node["threadPullRequest"])
	}
	if expected == nil || parent["id"] != expected {
		return githubPROperationError(r.operation, r.operation, githubError("GitHubSubjectScopeError", "The named subject did not belong to the named pull request."))
	}
	return nil
}

func (r githubDiscussionRequest) write(ctx context.Context, name string, vars object) error {
	_, err := r.graph(ctx, name, vars)
	return err
}

func (r githubDiscussionRequest) mutate(ctx context.Context, p object) error {
	ref := r.variables(p["number"])
	body := rawString(p, "body")
	switch r.operation {
	case "comment", "updateComment", "replyToThread":
		if strings.Trim(body, jsWhitespace) == "" {
			if r.operation == "replyToThread" {
				return r.refused("A reply cannot be empty.")
			}
			return r.refused("A comment cannot be empty.")
		}
	}
	switch r.operation {
	case "requestReviewers", "setLabels":
		return r.changeCandidates(ctx, ref, p)
	case "submitReview":
		return r.submitReview(ctx, ref, p)
	case "update":
		return r.updatePull(ctx, ref, p)
	case "updateComment":
		return r.updateComment(ctx, ref, p)
	case "setReaction":
		return r.setReaction(ctx, ref, p)
	}
	if err := r.checkViewer(ctx, ref); err != nil {
		return err
	}
	if r.operation == "comment" {
		id, err := r.nodeID(ctx, ref)
		if err != nil {
			return err
		}
		return r.write(ctx, "AddComment", object{"subjectId": id, "body": body})
	}
	id := str(p, "threadId")
	if err := r.checkSubject(ctx, ref, id); err != nil {
		return err
	}
	if r.operation == "replyToThread" {
		return r.write(ctx, "AddReviewThreadReply", object{"threadId": id, "body": body})
	}
	name := "UnresolveReviewThread"
	if p["resolved"] == true {
		name = "ResolveReviewThread"
	}
	return r.write(ctx, name, object{"threadId": id})
}

func (r githubDiscussionRequest) updatePull(ctx context.Context, ref, p object) error {
	vars := object{}
	for _, field := range []string{"title", "body", "maintainerCanModify"} {
		if value := p[field]; value != nil {
			vars[field] = value
		}
	}
	if len(vars) == 0 {
		return r.refused("Nothing was changed.")
	}
	id, err := r.nodeID(ctx, ref)
	if err != nil {
		return err
	}
	vars["pullRequestId"] = id
	return r.write(ctx, "UpdatePullRequest", vars)
}

func (r githubDiscussionRequest) updateComment(ctx context.Context, ref, p object) error {
	id := str(p, "commentId")
	if err := r.checkSubject(ctx, ref, id); err != nil {
		return err
	}
	name := "UpdateIssueComment"
	if p["kind"] == "review-comment" {
		name = "UpdateReviewComment"
	}
	return r.write(ctx, name, object{"commentId": id, "body": p["body"]})
}

func (r githubDiscussionRequest) setReaction(ctx context.Context, ref, p object) error {
	id, ok := p["subjectId"].(string)
	var err error
	if ok {
		err = r.checkSubject(ctx, ref, id)
	} else {
		id, err = r.nodeID(ctx, ref)
	}
	if err != nil {
		return err
	}
	content := strings.ToUpper(strings.ReplaceAll(str(p, "content"), "-", "_"))
	name := "RemoveReaction"
	if p["reacted"] == true {
		name = "AddReaction"
	}
	return r.write(ctx, name, object{"subjectId": id, "content": content})
}
