package server

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	weburl "github.com/nationallibraryofnorway/whatwg-url/url"
)

//go:embed mcp_thread_pulls_tool.json
var mcpThreadPullsSchema []byte

//go:embed mcp_merge_tool.json
var mcpMergeSchema []byte

//go:embed mcp_pull_create_tool.json
var mcpPullCreateSchema []byte

//go:embed mcp_pull_read_tool.json
var mcpPullReadSchema []byte

//go:embed mcp_pull_review_tool.json
var mcpPullReviewSchema []byte

//go:embed mcp_pull_respond_tool.json
var mcpPullRespondSchema []byte

//go:embed mcp_pull_update_tool.json
var mcpPullUpdateSchema []byte

//go:embed mcp_write_guides_tool.json
var mcpWriteGuidesSchema []byte

//go:embed mcp_read_guide_tool.json
var mcpReadGuideSchema []byte

//go:embed mcp_pull_list_tool.json
var mcpPullListSchema []byte

//go:embed mcp_ci_tools.json
var mcpCISchema []byte

var mcpTools = sync.OnceValue(func() []object {
	tools := slices.Clone(mcpThreadTools())
	for _, schema := range [][]byte{mcpWriteGuidesSchema, mcpReadGuideSchema, mcpPullReadSchema, mcpPullListSchema, mcpPullCreateSchema, mcpPullUpdateSchema, mcpPullRespondSchema, mcpPullReviewSchema, mcpMergeSchema} {
		var tool object
		if err := json.Unmarshal(schema, &tool); err != nil {
			panic(err)
		}
		tools = append(tools, tool)
	}
	var ci []object
	if err := json.Unmarshal(mcpCISchema, &ci); err != nil {
		panic(err)
	}
	return append(tools, ci...)
})

func mcpForgeTool(name string) bool {
	return name == "ci_logs" || name == "read_pull_request_guide" || name == "list_thread_pull_requests" || mcpForgeWriteTool(name) || name == "pull_request_list" || name == "pull_request_read"
}

func mcpForgeWriteTool(name string) bool {
	return name == "ci_rerun" || name == "write_pull_request_guides" || isMcpPullLinkWrite(name) || name == "pull_request_create" || name == "pull_request_merge" || name == "pull_request_update" || name == "pull_request_respond" || name == "pull_request_review"
}

func mcpTaggedError(tag, message string) object {
	result := mcpTextError(message)
	result["_meta"] = object{"website.effect/toolError": object{"kind": "failure", "tag": tag}}
	return result
}

func mcpTextError(message string) object {
	return object{"isError": true, "content": []object{{"type": "text", "text": message}}}
}

func (s *Server) mcpPullWrite(ctx context.Context, name string, args object, caller mcpCaller) object {
	if caller.thread == "" && !slices.Contains(caller.Scopes, "orchestration:operate") {
		return mcpTextError("This tool changes the environment, and this MCP client was approved for read-only access.")
	}
	if caller.Peer == 1 && caller.Ceiling != "full-access" {
		return mcpTextError("This work was started from " + caller.label + " through a linked environment, so it cannot start work here that is not its link's. A link paired with full access is not limited this way.")
	}
	var thread object
	if caller.thread != "" {
		var err error
		thread, err = s.mcpCallingThread(ctx, caller.thread)
		if err != nil {
			return mcpTextError("The operation could not be completed.")
		}
		if !caller.liveThread(thread) {
			return mcpTextError("The calling provider no longer owns an active thread run.")
		}
		if link := effectiveLinkOrigin(thread); link != nil && link["access"] != "full-access" {
			return mcpTextError("This work was started from " + rawString(link, "label") + " through a linked environment, so it cannot start work here that is not its link's. A link paired with full access is not limited this way.")
		}
	}
	if name == "pull_request_update" && mcpUpdateEmpty(args) {
		return mcpTextError("Pass title, body, ready, state, addLabels, removeLabels, or requestReviewers.")
	}
	if name == "pull_request_respond" {
		if args["body"] == nil && (args["reviewThreadId"] == nil || args["resolved"] == nil) {
			return mcpTextError("Pass body, or reviewThreadId with resolved.")
		}
		if args["reviewThreadId"] == nil && args["resolved"] != nil {
			return mcpTextError("resolved needs reviewThreadId.")
		}
	}
	if name == "write_pull_request_guides" {
		return s.mcpWritePullGuides(ctx, thread, args)
	}
	if name == "pull_request_review" && args["verdict"] == "approve" && args["expectedHeadSha"] == nil {
		return mcpTextError("Approving needs expectedHeadSha: the headSha pull_request_read reported for the commits you reviewed.")
	}
	if thread == nil {
		return mcpTaggedError("PullRequestThreadRequiredError", "Pass threadId: this MCP client is not running inside a T3 thread.")
	}
	if name == "pull_request_create" {
		return s.mcpCreatePull(ctx, caller, thread, args)
	}
	if name == "pull_request_merge" {
		return s.mcpThreadMerge(ctx, args, thread)
	}
	target, failure := s.mcpLocatedPull(ctx, thread, args)
	if failure != nil {
		return failure
	}
	if name == "ci_rerun" {
		return s.mcpRerunChecks(ctx, thread, target, args)
	}
	if name == "pull_request_review" {
		return s.mcpReviewPull(ctx, target, args)
	}
	if name == "pull_request_respond" {
		return s.mcpRespondPull(ctx, target, args)
	}
	return s.mcpUpdatePull(ctx, target, args)
}

func mcpPullFailure(err error) object {
	return mcpTextError(mcpPullErrorMessage(err))
}

func mcpPullErrorMessage(err error) string {
	if e, ok := err.(*rpcFailure); ok {
		if tag := str(e.value, "_tag"); tag == "PullRequestOperationError" {
			return "Pull request operation " + str(e.value, "operation") + " failed: " + str(e.value, "detail")
		}
		if why := str(e.value, "requirement"); why != "" {
			return why
		}
		if e.value["reason"] == "provider-unsupported" {
			return "Change requests cannot be browsed for this project's host yet."
		}
	}
	return "Could not read this thread's project."
}

func (s *Server) mcpForgeVisible(ctx context.Context, threadID string) bool {
	if threadID == "" {
		return true
	}
	m := &s.mcpThreads
	m.mu.Lock()
	cred := m.threads[threadID]
	if cred != nil && time.Now().Before(cred.forgeUntil) {
		visible := cred.forge
		m.mu.Unlock()
		return visible
	}
	m.mu.Unlock()
	visible := true
	if thread, err := threadRow(s.exportReaders, threadID); err == nil {
		project, _ := projectFrom(s.exportReaders, rawString(thread, "projectId"))
		visible = project != nil && project["deletedAt"] == nil && s.githubProjectRoute(ctx, project).host != ""
	}
	m.mu.Lock()
	if cred != nil && m.threads[threadID] == cred {
		cred.forge, cred.forgeUntil = visible, time.Now().Add(time.Minute)
	}
	m.mu.Unlock()
	return visible
}

var githubRepoComponent = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

func mcpPullURL(route githubProjectRoute, repository string, number any) string {
	parts := strings.Split(repository, "/")
	if len(parts) != 2 || slices.ContainsFunc(parts, func(s string) bool { return s == "." || s == ".." || !githubRepoComponent.MatchString(s) }) {
		return ""
	}
	origin := "https://" + route.host
	if remote, err := weburl.Parse(route.remote); err == nil && (remote.Scheme() == "http" || remote.Scheme() == "https") && (strings.EqualFold(remote.Hostname(), route.host) || strings.EqualFold(remote.Host(), route.host)) {
		origin = remote.Scheme() + "://" + remote.Host()
	}
	u, err := weburl.ParseRef(origin, "/"+repository+"/pull/"+jsJSON(number))
	if err != nil {
		return ""
	}
	return u.Href(false)
}

func (s *Server) mcpCallingThread(ctx context.Context, id string) (object, error) {
	tx, err := s.exportReaders.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	stored, err := threadRow(tx, id)
	if err != nil {
		return nil, err
	}
	if _, ok := decodeStoredShape(storageContracts.Roots["OrchestrationV2AppThreadJson"], stored, ""); !ok {
		return nil, errors.New("invalid stored thread")
	}
	rows, err := shellThreadRows(tx, "t.thread_id=?", id)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return rows[0], tx.Commit()
}

func (caller mcpCaller) liveThread(thread object) bool {
	background := slices.ContainsFunc(arrayField(thread, "pendingBackgroundTasks"), func(v any) bool {
		t := asObject(v)
		return t["kind"] == "subagent" && t["providerInstanceId"] == caller.provider
	})
	return thread["archivedAt"] == nil && thread["providerInstanceId"] == caller.provider && (thread["activeRunId"] != nil || background)
}

type mcpPullTarget struct {
	ref      object
	route    githubProjectRoute
	url      string
	unsynced bool
}

func (t mcpPullTarget) identity() object {
	return object{"host": t.ref["host"], "repository": t.ref["repository"], "number": t.ref["number"], "url": t.url}
}

func (s *Server) mcpPullTarget(ctx context.Context, thread, args object) (mcpPullTarget, object) {
	projectID := rawString(thread, "projectId")
	project, err := projectFrom(s.exportReaders, projectID)
	if err != nil || project["deletedAt"] != nil {
		return mcpPullTarget{}, mcpTextError("No project in this environment is a checkout of " + str(args, "repository") + ", so its pull requests cannot be read here. Add one with t3_project_create.")
	}
	own := s.githubProjectRoute(ctx, project)
	repo, number := str(args, "repository"), args["number"]
	var unsynced bool
	if number == nil {
		link := asObject(thread["branchPullRequest"])
		if link == nil {
			for _, v := range storedPullLinks(thread) {
				row := asObject(v)
				snap := asObject(row["snapshot"])
				if row["source"] == "created" && (snap == nil || snap["headBranch"] == thread["branch"]) {
					link = row
				}
			}
			unsynced = link != nil && link["snapshot"] == nil
		}
		if link == nil {
			return mcpPullTarget{}, mcpTextError(mcpBranchNoPR)
		}
		repo, number = str(link, "repository"), link["number"]
	}
	if repo == "" {
		repo = own.repository
	}
	repo = strings.ToLower(repo)
	pullURL := mcpPullURL(own, repo, number)
	if pullURL == "" {
		return mcpPullTarget{}, mcpTextError("Pass repository as owner/repo, without the host.")
	}
	ref := object{"host": own.host, "repository": repo, "number": number, "projectId": projectID}
	route, err := s.resolvePullRoute(ctx, ref, false)
	if err != nil {
		return mcpPullTarget{}, mcpPullFailure(err)
	}
	return mcpPullTarget{ref: ref, route: route, url: pullURL, unsynced: unsynced}, nil
}

func (s *Server) mcpThreadMerge(ctx context.Context, args, thread object) object {
	target, failure := s.mcpPullTarget(ctx, thread, args)
	if failure != nil {
		return failure
	}
	ref := target.ref
	number := ref["number"]
	r := githubDiscussionRequest{server: s, route: target.route, operation: "summary"}
	if target.unsynced {
		summary, err := r.readActionSummary(ctx, number)
		if err != nil {
			return mcpPullFailure(err)
		}
		if summary["headRefName"] != thread["branch"] {
			return mcpTextError(mcpBranchNoPR)
		}
	}
	ref["action"] = "merge"
	if args["auto"] == true {
		ref["action"] = "enable-auto-merge"
	}
	ref["expectedHeadSha"] = str(args, "expectedHeadSha")
	if args["method"] != nil {
		ref["mergeMethod"] = args["method"]
	}
	if args["stack"] == true {
		failure := r.mcpMergeStackScope(ctx, ref)
		if failure != nil {
			return failure
		}
	}
	if _, err := s.mutatePullDiscussion(ctx, "runAction", ref); err != nil {
		return mcpPullFailure(err)
	}
	summary, err := r.readActionSummary(ctx, number)
	if err != nil {
		return mcpPullFailure(err)
	}
	result := target.identity()
	result["state"] = stackLayerState(object{"state": summary["state"], "merged_at": summary["mergedAt"]})
	return mcpToolResult(orderedIdentityJSON(result, "host", "repository", "number", "url", "state"))
}

const mcpBranchNoPR = "This thread's branch has no known PR. Pass number, or open one with pull_request_create."

func (r githubDiscussionRequest) mcpMergeStackScope(ctx context.Context, input object) object {
	r.operation = "stack"
	stack, err := r.stackDetails(ctx, input["number"], true)
	if err != nil {
		return mcpPullFailure(err)
	}
	rows := arrayField(stack, "pull_requests")
	target := slices.IndexFunc(rows, func(v any) bool { return asObject(v)["number"] == input["number"] })
	if target < 0 {
		return mcpTextError("PR #" + jsJSON(input["number"]) + " is not in a stack this host can merge. Merge it without stack.")
	}
	heads := []any{}
	for _, v := range rows[:target+1] {
		row := asObject(v)
		if stackLayerState(row) == "merged" {
			continue
		}
		head, ok := asObject(row["head"])["sha"].(string)
		if row["number"] == input["number"] {
			expected := str(input, "expectedHeadSha")
			if head != expected && !(reviewHeadPrefix.MatchString(expected) && strings.HasPrefix(strings.ToLower(head), strings.ToLower(expected))) {
				head = expected
			}
		} else if !ok {
			return mcpTextError("The host did not report PR #" + jsJSON(row["number"]) + "'s head, so the stack cannot be pinned. Try again.")
		}
		heads = append(heads, object{"number": row["number"], "headSha": head})
	}
	input["stackNumber"], input["expectedStackHeads"] = stack["number"], heads
	return nil
}
