package server

import (
	"context"
	"slices"
	"strings"
	"time"
)

func (r githubDiscussionRequest) stackError(kind, detail string, cause object) error {
	return githubPROperationError(r.operation, "runAction", &githubFailure{detail, namedCause(kind, detail, cause)})
}

func (r githubDiscussionRequest) stackResponse(ctx context.Context, path, method, schema string, body object) (any, error) {
	raw, f := r.apiValue(ctx, path, body, githubHTTPOptions{method: method, quota: githubQuotaReserve})
	var issue string
	if f != nil {
		if f.cause["_id"] != "Cause" {
			return nil, githubPROperationError(r.operation, "runAction", f)
		}
		issue = "Expected a valid JSON string"
	} else {
		shape := storageContracts.Roots[schema]
		if value, ok := decodeStoredShape(shape, raw, ""); ok {
			return value, nil
		}
		message := (shapeErrorFormat{undefinedLabel: "undefined"}).failure(shape, raw, "").Error()
		issue = strings.TrimSuffix(message, "\n  at ")
	}
	cause := githubRestDecode(issue).cause
	if schema == "GitHubAsyncMerge" {
		cause = namedCause("SchemaError", issue, nil)
	}
	return nil, r.stackError("GitHubStackResponseInvalidError", "GitHub returned an unreadable stack operation response.", cause)
}

func stackLayerState(row object) string {
	if str(row, "merged_at") != "" {
		return "merged"
	}
	switch strings.ToLower(str(row, "state")) {
	case "closed":
		return "closed"
	case "merged":
		return "merged"
	}
	return "open"
}

type pinnedStack struct {
	base, target, mergedHead string
	layers                   []stackBranch
}
type stackBranch struct {
	number      float64
	branch, sha string
}

func (r githubDiscussionRequest) pinStack(ctx context.Context, ref, p object) (*pinnedStack, error) {
	value, err := r.stackResponse(ctx, githubRepoPath(ref)+"/stacks?pull_request="+jsJSON(ref["number"]), "GET", "GitHubStacks", nil)
	if err != nil {
		return nil, err
	}
	changed := func() (*pinnedStack, error) {
		return nil, r.stackError("GitHubStackChangedError", "The stack changed. Refresh it before trying again.", nil)
	}
	unsupported := func() (*pinnedStack, error) {
		return nil, r.stackError("GitHubStackUnsupportedError", "This operation is not supported for this stack.", nil)
	}
	stacks := value.([]any)
	if len(stacks) == 0 || asObject(stacks[0])["number"] != p["stackNumber"] {
		return changed()
	}
	rows := arrayField(asObject(stacks[0]), "pull_requests")
	target := slices.IndexFunc(rows, func(v any) bool { return asObject(v)["number"] == ref["number"] })
	rebase := p["action"] == "update-branch"
	if target < 0 || (rebase && target != len(rows)-1) {
		return changed()
	}
	if !rebase && stackLayerState(asObject(rows[target])) != "open" {
		return unsupported()
	}
	expected := arrayField(p, "expectedStackHeads")
	heads := make(map[float64]string, len(expected))
	for _, v := range expected {
		head := asObject(v)
		heads[head["number"].(float64)] = rawString(head, "headSha")
	}
	stack := asObject(stacks[0])
	base, ok := stack["base"].(string)
	if !ok {
		base = rawString(asObject(stack["base"]), "ref")
	}
	result := &pinnedStack{base: base, target: rawString(asObject(asObject(rows[target])["head"]), "sha")}
	unavailable := false
	for i, v := range rows[:target+1] {
		row := asObject(v)
		state := stackLayerState(row)
		if state == "merged" {
			continue
		}
		head := asObject(row["head"])
		sha := rawString(head, "sha")
		if len(result.layers) == 0 && i > 0 {
			result.mergedHead = rawString(asObject(asObject(rows[i-1])["head"]), "sha")
		}
		result.layers = append(result.layers, stackBranch{row["number"].(float64), rawString(head, "ref"), sha})
		if sha == "" || heads[row["number"].(float64)] != sha || (rebase && strings.HasPrefix(sha, "-")) {
			return changed()
		}
		unavailable = unavailable || (!rebase && row["draft"] == true) || state != "open"
	}
	if len(expected) != len(result.layers) || len(heads) != len(result.layers) {
		return changed()
	}
	if unavailable || len(result.layers) == 0 {
		return unsupported()
	}
	return result, nil
}

func (r githubDiscussionRequest) runStackAction(ctx context.Context, ref, p object) error {
	action := str(p, "action")
	if action == "disable-auto-merge" {
		id, err := r.nodeID(ctx, ref)
		if err != nil {
			return err
		}
		_, err = r.actionMutation(ctx, "DisableStackAutoMerge", object{"pullRequestId": id})
		return err
	}
	stack, err := r.pinStack(ctx, ref, p)
	if err != nil {
		return err
	}
	if action == "update-branch" {
		return r.rebaseStack(ctx, ref, stack)
	}
	method := str(p, "mergeMethod")
	if method == "" {
		method = "merge"
	}
	if action == "enable-auto-merge" {
		id, err := r.nodeID(ctx, ref)
		if err != nil {
			return err
		}
		const name = "EnablePullRequestAutoMerge"
		input := object{"pullRequestId": id, "mergeMethod": strings.ToUpper(method), "expectedHeadOid": stack.target, "includeStack": true}
		result, f := r.apiRequest(ctx, "", object{"operationName": name, "query": storageContracts.GraphDocuments[name], "variables": object{"input": input}}, githubHTTPOptions{typedGraphQL: true, quota: githubQuotaReserve})
		if f == nil {
			return nil
		}
		if f.cause["name"] != "GitHubApiResponseError" || !slices.ContainsFunc(arrayField(result, "errors"), func(e any) bool {
			return strings.Contains(rawString(asObject(e), "message"), "already mergeable")
		}) {
			_, err = r.decodeGraph(name, "runPullRequestAction", "runAction", result, f)
			return err
		}
		stack, err = r.pinStack(ctx, ref, p)
		if err != nil {
			return err
		}
	}
	path := githubRepoPath(ref) + "/pulls/" + jsJSON(ref["number"]) + "/merge-async"
	body := object{"merge_method": method, "merge_action": "default", "sha": stack.target}
	value, err := r.stackResponse(ctx, path, "PUT", "GitHubAsyncMerge", body)
	deadline := time.Now().Add(5 * time.Minute)
	for backoff := time.Second; err == nil && asObject(value)["status"] == "pending" && time.Now().Before(deadline); backoff = min(2*backoff, 10*time.Second) {
		id := rawString(asObject(asObject(value)["details"]), "uuid")
		if id == "" {
			return r.stackError("GitHubStackResponseInvalidError", "GitHub returned an unreadable stack operation response.", nil)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		value, err = r.stackResponse(ctx, path+"/"+starSegment(id), "GET", "GitHubAsyncMerge", nil)
	}
	if err != nil {
		return err
	}
	switch asObject(value)["status"] {
	case "failed":
		return r.stackError("GitHubStackMergeRejectedError", "GitHub refused the stack merge. Check the stack's branch rules and merge requirements.", asObject(value))
	case "pending":
		return r.stackError("GitHubStackMergePendingError", "The merge is still running on GitHub. Check its status there before submitting another request.", nil)
	default:
		return nil
	}
}

func (r githubDiscussionRequest) readStack(ctx context.Context, path string, list bool) (object, error) {
	var key, etag string
	var status int
	opts := githubHTTPOptions{quota: githubQuotaOrdinary, status: &status, etag: &etag}
	cache := &r.server.github.workflowEtags
	previous := readCacheEntry{}
	if list {
		token, f := r.credential(ctx)
		if f != nil {
			return nil, githubPROperationError("stack", "getChangeRequestStack", f)
		}
		r.pinned = token
		key = githubTokenScope(token) + "\x00" + r.route.host + "\x00" + path
		previous = cache.entry(key)
		opts.ifNoneMatch = previous.value
	}
	raw, f := r.apiValue(ctx, path, nil, opts)
	if f != nil && f.cause["name"] == "GitHubApiNotFoundError" {
		return nil, nil
	}
	if status == 304 && previous.value != "" && f == nil {
		cache.putBody(key, previous.value, previous.body, time.Hour)
		return previous.body, nil
	}
	if !list {
		raw = []any{raw}
	}
	const message = "GitHub returned an unreadable getPullRequestStack response."
	shape := storageContracts.Roots["GitHubStacks"]
	var cause object
	if f != nil {
		if f.cause["_id"] != "Cause" {
			return nil, githubPROperationError("stack", "getChangeRequestStack", f)
		}
		cause = f.cause
	} else if value, ok := decodeStoredShape(shape, raw, ""); ok {
		var stack object
		if rows := value.([]any); len(rows) > 0 {
			stack = asObject(rows[0])
		}
		if list {
			cache.putBody(key, etag, stack, time.Hour)
		}
		return stack, nil
	} else {
		why := strings.TrimSuffix((shapeErrorFormat{undefinedLabel: "undefined"}).failure(shape, raw, "").Error(), "\n  at ")
		cause = githubRestDecode(why).cause
	}
	return nil, githubPROperationError("stack", "getChangeRequestStack", &githubFailure{message, namedCause("GitHubPullRequestReadError", message, cause)})
}

func (r githubDiscussionRequest) stackDetails(ctx context.Context, number any, details bool) (object, error) {
	ref := r.variables(number)
	path := githubRepoPath(ref) + "/stacks"

	stack, err := r.readStack(ctx, path+"?pull_request="+jsJSON(number), true)
	if err == nil && stack != nil && details {
		stack, err = r.readStack(ctx, path+"/"+jsJSON(stack["number"]), false)
	}
	return stack, err
}
