package server

import (
	"context"
	"fmt"
	"strings"
	"time"
)

func githubPullState(pr object) string {
	if githubText(pr, "mergedAt") != nil {
		return "merged"
	}
	switch strings.ToUpper(str(pr, "state")) {
	case "MERGED":
		return "merged"
	case "CLOSED":
		return "closed"
	}
	return "open"
}

func pullDetailTTL(pr object) time.Duration {
	if pr["state"] == "merged" {
		return 10 * time.Minute
	}
	return time.Minute
}

func (r githubDiscussionRequest) readPreview(ctx context.Context, number any) (object, error) {
	const provider = "getChangeRequestPreview"
	if _, ok := r.server.github.quota.providerLease(r.providerKey(), false); !ok {
		return nil, githubPROperationError(r.operation, provider, pausedGitHub(r.route.host))
	}
	page, err := r.graph(ctx, "PullRequestPreview", r.variables(number))
	if err != nil {
		return nil, err
	}
	pr := asObject(asObject(page["repository"])["pullRequest"])
	if pr == nil {
		return nil, githubPROperationError(r.operation, provider, commentNotFound())
	}
	return object{
		"projectId": r.route.project["id"], "repository": r.route.repository, "number": pr["number"],
		"title": pr["title"], "url": pr["url"], "author": githubActor(asObject(pr["author"])),
		"state": githubPullState(pr), "isDraft": pr["isDraft"], "createdAt": pr["createdAt"],
	}, nil
}

func (s *Server) pullPreview(ctx context.Context, input object) (object, error) {
	r, err := s.cachedPullReader(ctx, "preview", input)
	if err != nil {
		return nil, err
	}
	key, _ := r.memoryCacheKey(input)
	result, err := s.pullRevisions.previews.get(ctx, key, 128, func() (object, time.Duration, error) {
		pr, err := r.readPreview(ctx, input["number"])
		return pr, pullDetailTTL(pr), err
	})
	if err != nil {
		return nil, err
	}
	shape := storageContracts.Roots["PullRequestPreview"]
	value, ok := decodeStoredShape(shape, result, "")
	if !ok {
		return nil, fmt.Errorf("Failed to encode response for RPC %q: %w", "pullRequests.preview", settingShapeError(shape, result, "[\"value\"]"))
	}
	return asObject(value), nil
}
