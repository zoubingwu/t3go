package server

import (
	"context"
	"maps"
	"slices"
	"strings"
	"time"
)

var githubVerdicts = []any{"comment", "approve", "request-changes"}
var githubUpdateMethods = []any{"merge", "rebase"}
var githubCapabilities = object{
	"diff": true, "comment": true, "actions": githubListActions, "mergeMethods": []any{"merge", "squash", "rebase"}, "deleteBranch": true, "updateMethods": githubUpdateMethods,
	"search": true, "reactions": true, "mentions": true, "referenceSigils": []any{"#"}, "viewedFiles": "host",
	"review":    object{"inlineComment": true, "rangeComment": true, "reply": true, "resolve": true, "verdicts": githubVerdicts},
	"reviewers": object{"request": true, "listCandidates": true, "searchCandidates": true},
	"edit":      object{"changeRequest": true, "comment": true, "maintainerEdits": true},
	"stacks":    true, "stackActions": true, "stackAutoMerge": true, "labels": true, "checksAlwaysReport": true, "withheldFileDiff": true,
}

func githubDetailPermissions(repo, pr, comparison object) object {
	write := githubWritePermission(repo["viewerPermission"])
	author := pr["viewerDidAuthor"] == true
	head := asObject(pr["headRepository"])
	v := object{"comment": true, "resolve": write || author, "verdicts": githubVerdicts, "requestReviewers": write,
		"labels":          write || strings.EqualFold(str(repo, "viewerPermission"), "TRIAGE"),
		"maintainerEdits": pr["state"] == "OPEN" && pr["isCrossRepository"] == true && author && asObject(pr["headRepositoryOwner"])["__typename"] == "User" && head != nil && pr["headRef"] != nil}
	actions := []any{}
	if head != nil && githubWritePermission(head["viewerPermission"]) && pr["headRef"] != nil {
		actions = append(actions, "delete-branch")
	}
	if write {
		v["stackRebase"] = true
		actions = append(actions, "merge")
		if repo["autoMergeAllowed"] == true && !slices.Contains([]any{"CLEAN", "HAS_HOOKS", "UNSTABLE"}, pr["mergeStateStatus"]) {
			actions = append(actions, "enable-auto-merge")
		}
		actions = append(actions, "disable-auto-merge", "revert", "approve-workflows")
	}
	if pr["viewerCanUpdate"] != false {
		actions = append(actions, "ready", "draft", "close", "reopen")
	}
	if comparison != nil && pr["viewerCanUpdateBranch"] == true {
		actions = append(actions, "update-branch")
		v["updateMethods"] = githubUpdateMethods
	}
	if author {
		v["verdicts"] = []any{"comment"}
	}
	v["actions"] = actions
	return v
}

func githubDetailReviewers(pr object) []any {
	users, teams := []any{}, []any{}
	for _, v := range arrayField(asObject(pr["reviewRequests"]), "nodes") {
		raw := asObject(asObject(v)["requestedReviewer"])
		if login := githubText(raw, "login"); login != nil {
			users = append(users, object{"login": login, "name": nil, "avatarUrl": nil})
		}
		if login := githubText(raw, "combinedSlug"); login != nil {
			teams = append(teams, object{"login": login, "name": githubText(raw, "teamName"), "avatarUrl": githubText(raw, "teamAvatarUrl")})
		}
	}
	return append(users, teams...)
}

func githubDetailLabels(pr object) []any {
	labels := []any{}
	for _, v := range arrayField(asObject(pr["labels"]), "nodes") {
		raw := asObject(v)
		if name := githubText(raw, "name"); name != nil {
			labels = append(labels, object{"name": name, "color": githubText(raw, "color"), "description": githubText(raw, "description")})
		}
	}
	return labels
}

func (r githubDiscussionRequest) details(repo, checks object, viewer string) object {
	pr := asObject(repo["pullRequest"])
	v := githubSummaryReading(pr, r.route.host)
	delete(v, "reviewDecision")
	delete(v, "checksState")
	maps.Copy(v, checks)
	v["provider"], v["capabilities"] = "github", githubCapabilities
	v["projectId"], v["projectTitle"], v["workspaceRoot"] = r.route.project["id"], r.route.project["title"], r.route.project["workspaceRoot"]
	v["repository"], v["createdAt"], v["body"] = r.route.repository, pr["createdAt"], rawString(pr, "body")
	v["reviewers"], v["labels"] = githubDetailReviewers(pr), githubDetailLabels(pr)
	v["mergeCapabilities"] = object{"merge": repo["mergeCommitAllowed"], "squash": repo["squashMergeAllowed"], "rebase": repo["rebaseMergeAllowed"]}
	v["headRepositoryNameWithOwner"] = githubText(asObject(pr["headRepository"]), "nameWithOwner")
	v["maintainerCanModify"] = pr["maintainerCanModify"]
	v["autoMergeEnabled"] = pr["autoMergeRequest"] != nil
	if method := strings.ToLower(str(asObject(pr["autoMergeRequest"]), "mergeMethod")); slices.Contains([]string{"merge", "squash", "rebase"}, method) {
		v["autoMergeMethod"] = method
	}
	if sha := githubText(asObject(pr["mergeCommit"]), "oid"); sha != nil {
		v["mergeCommitSha"] = sha
	}
	if actor := githubActor(asObject(pr["mergedBy"])); actor != nil {
		v["mergedBy"] = actor
	}
	if sha := githubText(pr, "headRefOid"); sha != nil {
		v["headSha"] = sha
	}
	if viewer != "" {
		v["viewer"] = viewer
	}
	var comparison object
	if pr["state"] == "OPEN" {
		comparison = asObject(asObject(pr["baseRef"])["compare"])
	}
	v["viewerPermissions"] = githubDetailPermissions(repo, pr, comparison)
	v["baseComparison"] = "unknown"
	if behind, ok := comparison["behindBy"].(float64); ok {
		v["behindBy"], v["baseComparison"] = behind, "up-to-date"
		if behind > 0 {
			v["baseComparison"] = "behind"
		}
	}
	for _, raw := range arrayField(asObject(pr["mergeQueueRemovals"]), "nodes") {
		if raw == nil {
			continue
		}
		row := asObject(raw)
		delete(v, "mergeQueueRemoval")
		if id, ok := row["id"]; ok {
			v["mergeQueueRemoval"] = object{"id": id, "removedAt": row["createdAt"], "reason": githubText(row, "reason")}
		}
	}
	return v
}

func (r githubDiscussionRequest) coreChecks(ctx context.Context, number any) (object, object, error) {
	ref := r.variables(number)
	at := float64(time.Now().UnixMilli())
	repo, err := r.pullCore(ctx, ref, false)
	if err != nil {
		return nil, nil, err
	}
	pr := asObject(repo["pullRequest"])
	w, err := r.reviewWorkflows(ctx, ref, pr)
	if err != nil {
		return nil, nil, err
	}
	checks := w.fields(pr)
	checks["observedAt"] = at
	return repo, checks, nil
}

func (r githubDiscussionRequest) readDetail(ctx context.Context, input object) (object, object, error) {
	var repo, checks object
	var viewer string
	err := reviewParallel(ctx, func(ctx context.Context) error {
		var err error
		repo, checks, err = r.coreChecks(ctx, input["number"])
		return err
	}, func(ctx context.Context) error {
		if r.pinned != "" {
			id, _ := r.server.routingIdentityWithToken(ctx, r.route.host, r.pinned)
			viewer = id.viewer
		} else {
			viewer, _ = r.server.listViewer(ctx, r.route.host, []string{str(r.route.project, "workspaceRoot")})
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return r.details(repo, checks, viewer), checks, nil
}
