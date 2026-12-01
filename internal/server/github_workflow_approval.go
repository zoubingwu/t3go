package server

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
)

const workflowApprovalLimit = 1000

func (r githubDiscussionRequest) approvalError(kind, detail string) error {
	return githubPROperationError(r.operation, r.detailOperation(), githubError(kind, detail))
}
func (r githubDiscussionRequest) approvalReadError(cause object) error {
	const message = "GitHub returned an unreadable listWorkflowRunsRequiringApproval response."
	return githubPROperationError(r.operation, r.detailOperation(), &githubFailure{message, namedCause("GitHubPullRequestReadError", message, cause)})
}

func (r githubDiscussionRequest) approvalDecodeError(cause object) error {
	return r.approvalReadError(namedCause("GitHubPullRequestReadError", "GitHub returned an unreadable listWorkflowRunsRequiringApproval response.", cause))
}

type workflowHead struct {
	sha, branch, owner string
	fork               bool
}

func workflowHeadOf(pr object) workflowHead {
	return workflowHead{sha: str(pr, "headRefOid"), branch: rawString(pr, "headRefName"), owner: strings.ToLower(str(asObject(pr["headRepositoryOwner"]), "login")), fork: pr["isCrossRepository"] == true}
}

func (r githubDiscussionRequest) approvalHeads(ctx context.Context, ref object, head workflowHead) error {
	vars := maps.Clone(ref)
	delete(vars, "number")
	vars["head"] = head.branch
	seen := map[string]bool{}
	count, matches := 0, 0
	ours := false
	for {
		data, err := r.graph(ctx, "PullRequestHeads", vars)
		if err != nil {
			return err
		}
		connection := asObject(asObject(data["repository"])["pullRequests"])
		for _, v := range arrayField(connection, "nodes") {
			n := asObject(v)
			if n == nil {
				continue
			}
			count++
			if n["headRefOid"] == head.sha && n["isCrossRepository"] == head.fork && strings.ToLower(str(asObject(n["headRepositoryOwner"]), "login")) == head.owner {
				matches++
				ours = n["number"] == ref["number"]
			}
		}
		after := pageCursor(connection)
		if count > workflowApprovalLimit || seen[after] {
			return r.approvalError("GitHubWorkflowApprovalRefusedError", "GitHub returned more than 1000 pull requests for this head branch.")
		}
		if after == "" {
			break
		}
		seen[after] = true
		vars["after"] = after
	}
	if matches != 1 || !ours {
		return r.approvalError("GitHubWorkflowApprovalRefusedError", fmt.Sprintf("The head revision matched %d pull requests instead of uniquely matching #%s.", matches, jsJSON(ref["number"])))
	}
	return nil
}

func (r githubDiscussionRequest) approvalRuns(ctx context.Context, ref object, head workflowHead) ([]object, error) {
	path := githubRepoPath(ref) + "/actions/runs?head_sha=" + formEncode(head.sha) + "&branch=" + formEncode(head.branch) + "&event=pull_request&status=action_required&per_page=100"
	var rows []any
	err := reviewParallel(ctx, func(ctx context.Context) error { return r.approvalHeads(ctx, ref, head) }, func(ctx context.Context) error {
		if known := r.knownRuns; known != nil && known.sha == head.sha {
			for _, v := range known.rows {
				run := asObject(v)
				if (run["status"] == "action_required" || run["conclusion"] == "action_required") && run["head_branch"] == head.branch {
					rows = append(rows, run)
				}
			}
			if len(rows) > workflowApprovalLimit {
				return r.approvalError("GitHubWorkflowApprovalRefusedError", "GitHub returned more than 1000 workflow runs awaiting approval.")
			}
			return nil
		}
		for page := 1; ; page++ {
			value, f := r.apiRequest(ctx, fmt.Sprintf("%s&page=%d", path, page), nil, githubHTTPOptions{quota: r.detailQuota(), internalRead: true})
			if f != nil {
				if f.cause["_id"] == "Cause" {
					return r.approvalDecodeError(f.cause)
				}
				return r.approvalReadError(f.cause)
			}
			if value == nil {
				return r.approvalDecodeError(githubRestDecode("Expected object").cause)
			}
			if !validWorkflowPage(value) {
				msg := (shapeErrorFormat{undefinedLabel: "undefined"}).failure(storageContracts.Roots["GitHubWorkflowRuns"], value, "").Error()
				return r.approvalDecodeError(githubRestDecode(msg).cause)
			}
			pageRows := arrayField(value, "workflow_runs")
			rows = append(rows, pageRows...)
			if len(rows) > workflowApprovalLimit {
				return r.approvalError("GitHubWorkflowApprovalRefusedError", "GitHub returned more than 1000 workflow runs awaiting approval.")
			}
			if len(pageRows) < 100 {
				return nil
			}
		}
	})
	if err != nil {
		return nil, err
	}
	var matched []object
	for _, row := range rows {
		run := asObject(row)
		pulls := arrayField(run, "pull_requests")
		if len(pulls) == 0 && !head.fork {
			return nil, r.approvalReadError(namedCause("Error", "GitHub omitted workflow run pull-request associations.", nil))
		}
		if len(pulls) == 0 || slices.ContainsFunc(pulls, func(v any) bool { return asObject(v)["number"] == ref["number"] }) {
			matched = append(matched, run)
		}
	}
	return matched, nil
}

func (r githubDiscussionRequest) workflowHead(ctx context.Context, ref object) (workflowHead, error) {
	repo, err := r.pullCore(ctx, ref, false)
	if err != nil {
		return workflowHead{}, err
	}
	head := workflowHeadOf(asObject(repo["pullRequest"]))
	if head.sha == "" || head.owner == "" {
		return workflowHead{}, r.approvalError("GitHubWorkflowApprovalHeadUnavailableError", "GitHub did not report a complete head revision for #"+jsJSON(ref["number"])+".")
	}
	return head, nil
}

func (r githubDiscussionRequest) approveWorkflows(ctx context.Context, ref object) error {
	head, err := r.workflowHead(ctx, ref)
	if err != nil {
		return err
	}
	runs, err := r.approvalRuns(ctx, ref, head)
	if err != nil {
		return err
	}
	for _, run := range runs {
		id := run["id"]
		current, err := r.workflowHead(ctx, ref)
		if err != nil {
			return err
		}
		if head != current {
			return r.approvalError("GitHubWorkflowApprovalHeadChangedError", "The head revision of #"+jsJSON(ref["number"])+" changed before its workflows could be approved.")
		}
		pending, err := r.approvalRuns(ctx, ref, current)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(pending, func(run object) bool { return run["id"] == id }) {
			continue
		}
		path := githubRepoPath(ref) + "/actions/runs/" + jsJSON(id) + "/approve"
		_, f := r.apiRequest(ctx, path, nil, githubHTTPOptions{method: "POST", quota: githubQuotaReserve, statusOnly: true})
		if f != nil {
			return githubPROperationError(r.operation, r.detailOperation(), f)
		}
	}
	return nil
}
