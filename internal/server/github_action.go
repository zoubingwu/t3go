package server

import (
	"context"
	"regexp"
	"strings"
	"time"
)

var actionWrites = map[string]string{
	"ready": "MarkPullRequestReadyForReview", "draft": "ConvertPullRequestToDraft",
	"close": "ClosePullRequest", "reopen": "ReopenPullRequest",
	"disable-auto-merge": "DisablePullRequestAutoMerge", "revert": "RevertPullRequest",
}

var actionRefusals = map[string]string{
	"approve-workflows":  "You need write access on this repository to approve workflows from a fork pull request.",
	"delete-branch":      "You need write access on the source repository to delete its branch.",
	"merge":              "You need write access on this repository to merge.",
	"enable-auto-merge":  "Auto-merge needs write access on this repository, and the repository has to allow it.",
	"disable-auto-merge": "You need write access on this repository to stop it being merged for you once it is ready.",
	"ready":              "You need write access on this repository, or to have opened this change request, to mark it ready for review.",
	"draft":              "You need write access on this repository, or to have opened this change request, to return it to a draft.",
	"close":              "You need write access on this repository, or to have opened this change request, to close it.",
	"reopen":             "You need write access on this repository, or to have opened this change request, to reopen it.",
	"revert":             "You need write access on this repository to open a revert pull request.",
	"update-branch":      "You need write access on this repository, or to have opened this change request, to update its branch.",
}

func (r githubDiscussionRequest) runAction(ctx context.Context, p object) (object, error) {
	action, method := str(p, "action"), str(p, "mergeMethod")
	if p["stackNumber"] != nil {
		const unsupported = "This stack action is not supported or has no expected head revision."
		switch action {
		case "merge", "enable-auto-merge", "disable-auto-merge":
		case "update-branch":
			if p["updateMethod"] != "rebase" {
				return nil, r.refused(unsupported)
			}
		default:
			return nil, r.refused(unsupported)
		}
		if action != "disable-auto-merge" && p["expectedStackHeads"] == nil {
			return nil, r.refused(unsupported)
		}
	}
	if method != "" && method != "merge" && method != "squash" && method != "rebase" {
		return nil, r.refused("This host cannot merge with the " + method + " strategy.")
	}
	if _, supported := actionRefusals[action]; !supported {
		return nil, r.refused("This action is not yet implemented.")
	}
	if action == "delete-branch" && r.pinned == "" {
		token, f := r.server.repositoryToken(ctx, r.route)
		if f != nil {
			return nil, githubPROperationError(r.operation, "routeIdentity", f)
		}
		if _, err := r.server.routingIdentityWithToken(ctx, r.route.host, token); err != nil {
			if fail, ok := err.(*rpcFailure); ok && fail.value["_tag"] == "PullRequestOperationError" {
				fail.value["operation"] = r.operation
			}
			return nil, err
		}
		r.pinned = token
	}
	ref := r.variables(p["number"])
	allowed, err := r.actionAllowed(ctx, ref, action, p["stackNumber"] != nil)
	if err != nil {
		return nil, err
	}
	if !allowed {
		return nil, r.refused(actionRefusals[action])
	}
	if action != "update-branch" && p["updateMethod"] != nil {
		return nil, r.refused(actionRefusals["update-branch"])
	}
	sha, err := r.pinnedHead(ctx, ref, str(p, "expectedHeadSha"))
	if err != nil {
		return nil, err
	}

	if p["stackNumber"] != nil {
		defer r.server.refreshPullProject(rawString(r.route.project, "id"))
		return nil, r.runStackAction(ctx, ref, p)
	}
	if action == "approve-workflows" {
		r.detailProvider = "runAction"
		return nil, r.approveWorkflows(ctx, ref)
	}
	if action == "delete-branch" {
		return nil, r.deletePullBranch(ctx, ref)
	}
	observed := time.Now().UnixMilli()
	name := actionWrites[action]
	var vars object
	if name != "" {
		id, err := r.nodeID(ctx, ref)
		if err != nil {
			return nil, err
		}
		vars = object{"pullRequestId": id}
	} else if action == "update-branch" {
		state, err := r.freshActionState(ctx, ref)
		if err != nil {
			return nil, err
		}
		if n, ok := asObject(asObject(state["baseRef"])["compare"])["behindBy"].(float64); ok && n == 0 {
			return nil, nil
		}
		method := "MERGE"
		if p["updateMethod"] == "rebase" {
			method = "REBASE"
		}
		name, vars = "UpdatePullRequestBranch", object{"pullRequestId": state["id"], "expectedHeadOid": state["headRefOid"], "updateMethod": method}
	} else {
		name, vars, err = r.mergeInput(ctx, ref, action, method, sha, str(p, "projectId"))
		if err != nil {
			return nil, err
		}
	}
	pr, err := r.actionMutation(ctx, name, vars)
	if err != nil || pr == nil {
		return nil, err
	}
	return r.actionSummary(pr, observed, str(p, "projectId")), nil
}

func (r githubDiscussionRequest) actionMutation(ctx context.Context, name string, vars object) (object, error) {
	body := object{"operationName": name, "query": storageContracts.GraphDocuments[name], "variables": vars}
	result, f := r.apiRequest(ctx, "", body, githubHTTPOptions{quota: githubQuotaReserve, typedGraphQL: true})
	if name == "RevertPullRequest" {
		_, err := r.decodeGraph(name, "revertPullRequest", "runAction", result, f)
		return nil, err
	}
	if f != nil {
		_, err := r.decodeGraph(name, "runPullRequestAction", "runAction", result, f)
		return nil, err
	}
	// The write succeeded even if the returned summary is unusable.
	data, ok := decodeStoredShape(storageContracts.Roots["GitHub"+name], result["data"], "")
	if !ok {
		return nil, nil
	}
	key := strings.ToLower(name[:1]) + name[1:]
	return asObject(asObject(asObject(data)[key])["pullRequest"]), nil
}

func (r githubDiscussionRequest) actionState(ctx context.Context, name string, vars object) (object, error) {
	body := object{"operationName": name, "query": storageContracts.GraphDocuments[name], "variables": vars}
	result, f := r.apiRequest(ctx, "", body, githubHTTPOptions{quota: githubQuotaReserve, typedGraphQL: true})
	if name == "PullRequestActionState" && f != nil {
		if missing, _ := reviewCoreErrors(arrayField(result, "errors")); missing {
			if _, ok := decodeStoredShape(storageContracts.Roots["GitHub"+name], result["data"], ""); ok {
				f = nil
			}
		}
	}
	data, err := r.decodeGraph(name, "runPullRequestAction", "runAction", result, f)
	if err != nil {
		return nil, err
	}
	pr := asObject(asObject(data["repository"])["pullRequest"])
	if pr == nil {
		return nil, githubPROperationError(r.operation, "runAction", commentNotFound())
	}
	return pr, nil
}

func (r githubDiscussionRequest) mergeInput(ctx context.Context, ref object, action, method, sha, project string) (string, object, error) {
	settings, err := r.server.settings()
	if err != nil {
		return "", nil, r.refused("Could not read merge settings.")
	}
	rewrite := settings["removeAgentCreditsOnMerge"] == true
	if v, ok := asObject(asObject(settings[projectOverrides])[project])["removeAgentCreditsOnMerge"].(bool); ok {
		rewrite = v
	}
	state, err := r.freshActionState(ctx, ref)
	if err != nil {
		return "", nil, err
	}
	if method == "" {
		method = "merge"
	}
	input := object{"pullRequestId": state["id"], "mergeMethod": strings.ToUpper(method)}
	if rewrite && method != "rebase" {
		ref["method"] = input["mergeMethod"]
		msg, err := r.actionState(ctx, "PullRequestMergeMessage", ref)
		if err != nil {
			return "", nil, err
		}
		if body := rawString(msg, "viewerMergeBodyText"); msg["isMergeQueueEnabled"] != true {
			if cleaned := removeAgentCredits(body); cleaned != body {
				input["commitBody"] = cleaned
				if sha == "" {
					sha = str(msg, "headRefOid")
				}
			}
		}
	}
	if sha != "" {
		input["expectedHeadOid"] = sha
	}
	ready := false
	switch strings.ToUpper(str(state, "mergeStateStatus")) {
	case "CLEAN", "UNSTABLE", "HAS_HOOKS":
		ready = true
	}
	name := "MergePullRequest"
	if state["isMergeQueueEnabled"] == true || action == "enable-auto-merge" && !ready {
		name = "EnablePullRequestAutoMerge"
	}
	return name, object{"input": input}, nil
}

func (r githubDiscussionRequest) actionSummary(pr object, observed int64, project string) object {
	summary := githubSummaryFields(pr)
	summary["projectId"], summary["provider"], summary["repository"] = project, "github", r.route.repository
	summary["observedAt"], summary["autoMergeEnabled"] = observed, pr["autoMergeRequest"] != nil
	if sha := str(pr, "headRefOid"); sha != "" {
		summary["headSha"] = sha
	}
	switch m := strings.ToLower(str(asObject(pr["autoMergeRequest"]), "mergeMethod")); m {
	case "merge", "squash", "rebase":
		summary["autoMergeMethod"] = m
	}
	return summary
}

func githubSummaryFields(pr object) object {
	summary := object{"headBranch": pr["headRefName"], "baseBranch": pr["baseRefName"], "author": nil}
	for _, k := range []string{"number", "title", "url", "isDraft", "updatedAt", "closedAt", "mergedAt"} {
		summary[k] = pr[k]
	}
	switch strings.ToUpper(str(pr, "state")) {
	case "CLOSED":
		summary["state"] = "closed"
	case "MERGED":
		summary["state"] = "merged"
	default:
		summary["state"] = "open"
	}
	if str(pr, "mergedAt") != "" {
		summary["state"] = "merged"
	}
	if a := asObject(pr["author"]); str(a, "login") != "" {
		actor := object{"login": str(a, "login"), "name": nil, "avatarUrl": nil}
		for _, k := range []string{"name", "avatarUrl"} {
			if v := str(a, k); v != "" {
				actor[k] = v
			}
		}
		if a["__typename"] == "Bot" {
			actor["isBot"] = true
		}
		summary["author"] = actor
	}
	return summary
}

func (r githubDiscussionRequest) freshActionState(ctx context.Context, ref object) (object, error) {
	vars := object{"owner": ref["owner"], "name": ref["name"], "number": ref["number"], "headRef": "refs/pull/" + jsJSON(ref["number"]) + "/head"}
	return r.actionState(ctx, "PullRequestActionState", vars)
}

func (r githubDiscussionRequest) actionAllowed(ctx context.Context, ref object, action string, stack bool) (bool, error) {
	if action == "update-branch" {
		r.detailProvider = "getViewerPermissions"
		repo, err := r.pullCore(ctx, ref, false)
		if err == nil {
			if stack {
				return githubWritePermission(repo["viewerPermission"]), nil
			}
			pr := asObject(repo["pullRequest"])
			return str(pr, "state") == "OPEN" && str(pr, "mergedAt") == "" && asObject(pr["baseRef"])["compare"] != nil && pr["viewerCanUpdateBranch"] == true, nil
		}
		if failure, ok := err.(*rpcFailure); ok && isActionReadLimited(failure) {
			return false, err
		}
	}
	repo, err := r.viewerRepository(ctx, ref)
	if err != nil {
		return false, err
	}
	write := githubWritePermission(repo["viewerPermission"])
	switch action {
	case "delete-branch":
		value, exists := asObject(asObject(repo["pullRequest"])["headRepository"])["viewerPermission"]
		if !exists {
			return false, nil
		}
		return githubWritePermission(value), nil
	case "update-branch":
		return stack && write, nil
	case "close", "reopen", "draft", "ready":
		return asObject(repo["pullRequest"])["viewerCanUpdate"] != false, nil
	case "enable-auto-merge":
		return write && repo["autoMergeAllowed"] == true, nil
	default:
		return write, nil
	}
}

func isActionReadLimited(f *rpcFailure) bool {
	cause := asObject(asObject(f.value["cause"])["cause"])
	switch cause["name"] {
	case "GitHubApiRateLimitError", "SourceControlRateLimitPausedError":
		return true
	}
	return false
}

// Merge queues can accept a write while leaving the PR open. Confirm the outcome
// before waking the thread settlement worker.
func (r githubDiscussionRequest) confirmMerge(ctx context.Context, p, pr object) {
	merged := strings.EqualFold(str(pr, "state"), "merged") || str(pr, "mergedAt") != ""
	if !merged || str(pr, "mergedAt") == "" {
		current, err := r.readActionSummary(ctx, p["number"])
		if err == nil {
			merged = merged || strings.EqualFold(str(current, "state"), "merged") || str(current, "mergedAt") != ""
		}
	}
	if merged {
		r.server.settlement.wakeFull()
	}
}

var githubSummaryRepository = regexp.MustCompile(`^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$`)

func (r githubDiscussionRequest) readActionSummary(ctx context.Context, number any) (object, error) {
	const name = "PullRequestSummary"
	if n, ok := number.(float64); !ok || n < 1 || n > 2147483647 || !githubSummaryRepository.MatchString(r.route.repository) {
		return nil, githubPROperationError(r.operation, "getChangeRequestSummary", githubError("GitHubRepositorySelectorError", "A repository was named that GitHub cannot address."))
	}
	ref := r.variables(number)
	vars := object{"_0_owner": ref["owner"], "_0_name": ref["name"], "_0_number": number, "_0_stacks": r.route.host == "github.com"}
	doc := strings.NewReplacer("$", "$_0_", "{repository(", "{_0_repository:repository(").Replace(storageContracts.GraphDocuments[name])
	result, f := r.apiRequest(ctx, "", object{"operationName": name, "query": doc, "variables": vars}, githubHTTPOptions{typedGraphQL: true, quota: githubQuotaOrdinary})
	if errs := arrayField(result, "errors"); len(errs) > 0 && f != nil && f.cause["name"] == "GitHubApiResponseError" {
		messages := make([]string, 0, len(errs))
		for _, entry := range errs {
			messages = append(messages, rawString(asObject(entry), "message"))
		}
		f = githubGraphFailure(name, "ResponseError", strings.Join(messages, "; "))
	}
	row := object{"data": object{"repository": asObject(result["data"])["_0_repository"]}}
	data, err := r.decodeGraph(name, "getPullRequestSummary", "getChangeRequestSummary", row, f)
	if err != nil {
		return nil, err
	}
	pr := asObject(asObject(data["repository"])["pullRequest"])
	if pr == nil {
		return nil, githubPROperationError(r.operation, "getChangeRequestSummary", commentNotFound())
	}
	return pr, nil
}

func githubWritePermission(value any) bool {
	if value == nil {
		return true
	}
	s, _ := value.(string)
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "WRITE", "ADMIN", "MAINTAIN":
		return true
	}
	return false
}
