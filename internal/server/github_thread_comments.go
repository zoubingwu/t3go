package server

import (
	"context"
	"fmt"
	"strings"
)

func githubActor(raw object) any {
	login := githubText(raw, "login")
	if login == nil {
		return nil
	}
	actor := object{"login": login, "name": githubText(raw, "name"), "avatarUrl": githubText(raw, "avatarUrl")}
	if raw["__typename"] == "Bot" {
		actor["isBot"] = true
	}
	return actor
}

func githubReactions(comment object, viewer string) []any {
	reactions := []any{}
	for _, v := range arrayField(comment, "reactionGroups") {
		group := asObject(v)
		content := strings.ToLower(strings.Trim(rawString(group, "content"), jsWhitespace))
		switch content {
		case "thumbs_up", "thumbs_down":
			content = strings.ReplaceAll(content, "_", "-")
		case "laugh", "hooray", "confused", "heart", "rocket", "eyes":
		default:
			continue
		}
		reactors := asObject(group["reactors"])
		actors := []any{}
		listed := 0
		for _, v := range arrayField(reactors, "nodes") {
			login, ok := githubText(asObject(v), "login").(string)
			if ok {
				listed++
				if strings.ToLower(login) != viewer {
					actors = append(actors, login)
				}
			}
		}
		count := max(reactors["totalCount"].(float64), float64(listed))
		if count > 0 {
			reactions = append(reactions, object{"content": content, "count": count, "actors": actors, "viewerHasReacted": group["viewerHasReacted"]})
		}
	}
	return reactions
}

func (s *Server) pullThreadComments(ctx context.Context, input object) (object, error) {
	const provider = "getReviewThreadComments"
	r, err := s.pullRequestReader(ctx, "threadComments", input)
	if err != nil {
		return nil, err
	}
	if _, ok := s.github.quota.providerLease(r.providerKey(), false); !ok {
		return nil, githubPROperationError(r.operation, provider, pausedGitHub(r.route.host))
	}
	vars := r.variables(input["number"])
	vars["threadId"], vars["after"] = input["threadId"], input["cursor"]
	page, err := r.graph(ctx, "ReviewThreadComments", vars)
	if err != nil {
		return nil, err
	}
	parent := asObject(asObject(page["repository"])["pullRequest"])["id"]
	thread := asObject(page["node"])
	if parent == nil || thread["__typename"] != "PullRequestReviewThread" || asObject(thread["pullRequest"])["id"] != parent {
		return nil, githubPROperationError(r.operation, provider, githubError("GitHubSubjectScopeError", "The named subject did not belong to the named pull request."))
	}
	viewer := strings.ToLower(strings.Trim(rawString(asObject(page["viewer"]), "login"), jsWhitespace))
	return githubThreadCommentPage(asObject(thread["comments"]), viewer)
}

func githubThreadCommentPage(connection object, viewer string) (object, error) {
	comments := []object{}
	hidden := 0
	for _, v := range arrayField(connection, "nodes") {
		raw := asObject(v)
		if raw == nil {
			continue
		}
		if raw["isMinimized"] == true {
			hidden++
			continue
		}
		id := githubText(raw, "id")
		if id == nil {
			return nil, fmt.Errorf("Failed to encode response for RPC %q: Expected a non-blank string\n  at [\"value\"][\"comments\"][%d][\"id\"]", "pullRequests.threadComments", len(comments))
		}
		comment := githubThreadComment(raw, viewer)
		comment["id"] = id
		comments = append(comments, comment)
	}
	page := asObject(connection["pageInfo"])
	var cursor any
	if page["hasNextPage"] == true {
		cursor = githubText(page, "endCursor")
	}
	return object{"comments": comments, "hiddenCount": hidden, "nextCursor": cursor}, nil
}

func githubThreadComment(raw object, viewer string) object {
	comment := object{"id": raw["id"], "author": githubActor(asObject(raw["author"])), "body": raw["body"], "createdAt": raw["createdAt"], "editedAt": raw["lastEditedAt"], "url": githubText(raw, "url"), "reactions": githubReactions(raw, viewer)}
	if url := githubText(asObject(raw["pullRequestReview"]), "url"); url != nil {
		comment["reviewUrl"] = url
	}
	return comment
}
