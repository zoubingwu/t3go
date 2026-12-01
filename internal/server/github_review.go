package server

import (
	"context"
	"regexp"
	"strings"
)

var reviewHeadPrefix = regexp.MustCompile(`^[0-9a-fA-F]{7,}$`)

func reviewLine(position object) (line any, side string) {
	if position["kind"] == "deleted" || position["kind"] == "context" && position["side"] == "left" {
		return position["oldLine"], "LEFT"
	}
	return position["newLine"], "RIGHT"
}

func reviewComments(entries []any) []object {
	out := make([]object, 0, len(entries))
	for _, entry := range entries {
		draft := asObject(entry)
		line, side := reviewLine(asObject(draft["position"]))
		comment := object{"path": draft["path"], "body": draft["body"], "line": line, "side": side}
		if pos := asObject(draft["startPosition"]); pos != nil {
			if first, firstSide := reviewLine(pos); first != line || firstSide != side {
				comment["start_line"], comment["start_side"] = first, firstSide
			}
		}
		out = append(out, comment)
	}
	return out
}

func (r githubDiscussionRequest) submitReview(ctx context.Context, ref, p object) error {
	verdict, body, entries := str(p, "verdict"), rawString(p, "body"), arrayField(p, "comments")
	if verdict != "approve" && strings.Trim(body, jsWhitespace) == "" && len(entries) == 0 {
		return r.refused("A review needs a summary or at least one comment.")
	}
	repo, err := r.viewerRepository(ctx, ref)
	if err != nil {
		return err
	}
	if verdict != "comment" && asObject(repo["pullRequest"])["viewerDidAuthor"] == true {
		label := "approve"
		if verdict == "request-changes" {
			label = "request changes on"
		}
		return r.refused("You need write access on this repository to " + label + " a change request.")
	}
	submission := object{"event": strings.ToUpper(strings.ReplaceAll(verdict, "-", "_")), "body": body, "comments": reviewComments(entries)}
	if sha, err := r.pinnedHead(ctx, ref, str(p, "expectedHeadSha")); err != nil {
		return err
	} else if sha != "" {
		submission["commit_id"] = sha
	}
	path := githubRepoPath(ref) + "/pulls/" + jsJSON(ref["number"]) + "/reviews"
	_, failure := r.apiRequest(ctx, path, submission, githubHTTPOptions{method: "POST", quota: githubQuotaReserve, statusOnly: true})
	if failure != nil {
		return githubPROperationError(r.operation, "submitReview", failure)
	}
	return nil
}

func (r githubDiscussionRequest) pinnedHead(ctx context.Context, ref object, expected string) (string, error) {
	if expected == "" {
		return "", nil
	}
	core, err := r.pullCore(ctx, ref, true)
	sha := str(asObject(core["pullRequest"]), "headRefOid")
	if err != nil {
		return "", err
	}
	if sha == expected || (reviewHeadPrefix.MatchString(expected) && strings.HasPrefix(strings.ToLower(sha), strings.ToLower(expected))) {
		return sha, nil
	}
	if sha == "" {
		sha = "unknown"
	}
	return "", r.refused("The head is now " + sha + ", not " + expected + ". Review the new commits first.")
}

func githubRepoPath(ref object) string {
	return "/repos/" + str(ref, "owner") + "/" + str(ref, "name")
}

func pageCursor(connection object) string {
	page := asObject(connection["pageInfo"])
	if page["hasNextPage"] == true {
		return str(page, "endCursor")
	}
	return ""
}

func checkConnection(pr object) object {
	for _, node := range arrayField(asObject(pr["commits"]), "nodes") {
		if node != nil {
			commit := asObject(asObject(node)["commit"])
			return asObject(asObject(commit["statusCheckRollup"])["contexts"])
		}
	}
	return nil
}

func (r githubDiscussionRequest) pullCore(ctx context.Context, ref object, includeWorkflows bool) (object, error) {
	if _, ok := r.server.github.quota.providerLease(r.providerKey(), r.detailQuota() == githubQuotaReserve); !ok {
		return nil, githubPROperationError(r.operation, r.detailOperation(), pausedGitHub(r.route.host))
	}
	public := r.route.host == "github.com"
	base := object{"owner": ref["owner"], "name": ref["name"], "number": ref["number"], "required": public}
	vars := object{"owner": ref["owner"], "name": ref["name"], "number": ref["number"], "required": public, "requestedReviewers": 100, "mergeQueue": public, "headRef": "refs/pull/" + jsJSON(ref["number"]) + "/head"}
	result, err := r.readReviewCore(ctx, vars)
	if err != nil {
		return nil, err
	}
	pr := asObject(asObject(result["repository"])["pullRequest"])
	if pr == nil {
		return nil, githubPROperationError(r.operation, r.detailOperation(), commentNotFound())
	}

	connection := checkConnection(pr)
	cursor := pageCursor(connection)
	for page := 1; cursor != "" && page < 10; page++ {
		base["after"] = cursor
		result, err := r.graph(ctx, "PullRequestCheckContexts", base)
		if err != nil {
			return nil, err
		}
		next := asObject(asObject(result["repository"])["pullRequest"])
		if next == nil || next["headRefOid"] != pr["headRefOid"] {
			const detail = "GitHub returned an unreadable getPullRequestDetail response."
			return nil, githubPROperationError(r.operation, r.detailOperation(), &githubFailure{detail, namedCause("GitHubPullRequestReadError", detail, namedCause("Error", "Pull request head changed while reading checks.", nil))})
		}
		nextConnection := checkConnection(next)
		after := pageCursor(nextConnection)
		if after == cursor {
			break
		}
		connection["nodes"] = append(arrayField(connection, "nodes"), arrayField(nextConnection, "nodes")...)
		cursor = after
	}
	if includeWorkflows {
		if _, err := r.reviewWorkflows(ctx, ref, pr); err != nil {
			return nil, err
		}
	}
	return asObject(result["repository"]), nil
}
