package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
)

var mcpReadSections = []string{"body", "checks", "threads", "comments", "diff"}

func mcpPullEnumIssues(key string, v any, allowed []string) []string {
	items, ok := v.([]any)
	if !ok {
		return []string{fmt.Sprintf("Expected array | null\n  at [%q]", key)}
	}
	var issues []string
	for i, item := range items {
		if text, _ := item.(string); !slices.Contains(allowed, text) {
			issues = append(issues, fmt.Sprintf("Expected \"%s\"\n  at [%q][%d]", strings.Join(allowed, "\" | \""), key, i))
		}
	}
	return issues
}

type mcpPullReadWindow struct {
	diff              string
	threads, comments int // -1 skips a list.
	resolved          bool
}

func mcpPullReadWindowOf(args object) (mcpPullReadWindow, bool) {
	page := mcpPullReadWindow{threads: -1, comments: -1, resolved: args["includeResolved"] == true}
	include := arrayField(args, "include")
	if slices.Contains(include, any("threads")) {
		page.threads = 0
	}
	if slices.Contains(include, any("comments")) {
		page.comments = 0
	}
	token := str(args, "cursor")
	if token == "" {
		return page, true
	}
	codec := base64.RawURLEncoding
	if strings.HasSuffix(token, "=") {
		codec = base64.URLEncoding
	}
	raw, err := codec.DecodeString(token)
	var v object
	if err != nil || json.Unmarshal(raw, &v) != nil {
		return page, false
	}
	if diff := str(v, "diff"); diff != "" {
		return mcpPullReadWindow{diff: diff, threads: -1, comments: -1}, true
	}
	offset := func(name string) (int, bool) {
		n, ok := v[name]
		if n == nil {
			return -1, ok
		}
		x, ok := n.(float64)
		if !ok || !safeInteger(x) || x < 0 {
			return -1, false
		}
		return int(x), true
	}
	var ok, threadsOK, commentsOK bool
	page.resolved, ok = v["includeResolved"].(bool)
	page.threads, threadsOK = offset("threads")
	page.comments, commentsOK = offset("comments")
	return page, ok && threadsOK && commentsOK
}

func (s *Server) mcpLocatedPull(ctx context.Context, thread, args object) (mcpPullTarget, object) {
	target, failure := s.mcpPullTarget(ctx, thread, args)
	if failure != nil {
		return mcpPullTarget{}, failure
	}
	if target.unsynced {
		summary, err := s.pullSummary(ctx, target.ref)
		if err != nil {
			return mcpPullTarget{}, mcpPullFailure(err)
		}
		if summary["headBranch"] != thread["branch"] {
			return mcpPullTarget{}, mcpTextError(mcpBranchNoPR)
		}
	}
	return target, nil
}

func (s *Server) mcpPullRead(ctx context.Context, args object, caller mcpCaller) object {
	page, ok := mcpPullReadWindowOf(args)
	if !ok {
		return mcpTaggedError("PullRequestCursorInvalidError", "This cursor is not from this tool. Pass a nextCursor from its last result.")
	}
	thread, failure := s.mcpReadForgeThread(ctx, caller)
	if failure != nil {
		return failure
	}
	target, failure := s.mcpLocatedPull(ctx, thread, args)
	if failure != nil {
		return failure
	}
	include := arrayField(args, "include")
	if str(args, "cursor") != "" {
		include = nil
	}
	wants := func(section string) bool { return slices.Contains(include, any(section)) }
	var detail, activity, diff object
	err := reviewParallel(ctx, func(ctx context.Context) error {
		r := githubDiscussionRequest{server: s, route: target.route, operation: "detail"}
		key, _ := r.memoryCacheKey(target.ref)
		var err error
		detail, err = r.cachedDetail(ctx, target.ref, key)
		return err
	}, func(ctx context.Context) error {
		readActivity := func(ctx context.Context) error {
			r := githubDiscussionRequest{server: s, route: target.route, operation: "activity"}
			var err error
			activity, err = r.cachedActivity(ctx, target.ref)
			return err
		}
		if !wants("diff") && page.diff == "" {
			return readActivity(ctx)
		}
		return reviewParallel(ctx, readActivity, func(ctx context.Context) error {
			ref := maps.Clone(target.ref)
			if page.diff != "" {
				ref["cursor"] = page.diff
			}
			var err error
			diff, err = s.pullDiff(ctx, ref)
			return err
		})
	})
	if err != nil {
		return mcpPullFailure(err)
	}

	result := target.identity()
	for _, k := range strings.Fields("title state isDraft headBranch baseBranch headSha mergeability behindBy autoMergeEnabled") {
		result[k] = detail[k]
	}
	if vis, ok := detail["visibility"]; ok {
		result["visibility"] = vis
	}
	result["author"] = asObject(detail["author"])["login"]
	checks := arrayField(detail, "checks")
	result["checks"] = mcpChecksSummary(checks)
	unresolved := 0
	for _, t := range arrayField(activity, "reviewThreads") {
		if asObject(t)["isResolved"] != true {
			unresolved++
		}
	}
	result["unresolvedThreads"] = unresolved
	if activity["reviewThreadsTruncated"] == true {
		result["unresolvedThreadsTruncated"] = true
	}
	if wants("body") {
		result["body"] = detail["body"]
	}
	if wants("checks") {
		result["checkRuns"] = checks
	}
	if page.threads >= 0 || page.comments >= 0 {
		result["conversation"] = s.mcpConversation(ctx, target.ref, activity, page)
	}
	if diff != nil {
		value := object{"patch": diff["patch"], "truncated": diff["truncated"], "nextCursor": nil}
		if cursor := str(diff, "nextCursor"); cursor != "" {
			value["nextCursor"] = base64.RawURLEncoding.EncodeToString([]byte(jsJSON(object{"diff": cursor})))
		}
		result["diff"] = value
	}
	return mcpToolResult(mcpResultJSON(storageContracts.Roots["peer-result:pull_request_read"], result))
}

// The MCP text block preserves the success schema's field order recursively.
func mcpResultJSON(shape int, v any) string {
	n := storageContracts.Nodes[shape]
	switch n.Type {
	case "Objects":
		if n.Index != nil && len(n.Fields) == 0 {
			return jsJSON(v)
		}
		row := asObject(v)
		parts := make([]string, 0, len(row))
		for _, key := range n.Order {
			if field, ok := row[key]; ok {
				parts = append(parts, jsJSON(key)+":"+mcpResultJSON(n.Fields[key], field))
			}
		}
		return "{" + strings.Join(parts, ",") + "}"
	case "Arrays":
		items, _ := v.([]any)
		parts := make([]string, len(items))
		for i, item := range items {
			parts[i] = mcpResultJSON(n.Item, item)
		}
		return "[" + strings.Join(parts, ",") + "]"
	case "Union":
		for _, id := range n.Members {
			branch := storageContracts.Nodes[id]
			switch value := v.(type) {
			case object:
				if branch.Type != "Objects" {
					continue
				}
				matches := true
				for _, key := range []string{"type", "_tag", "op", "__typename"} {
					if field, ok := branch.Fields[key]; ok && value[key] != nil {
						if _, ok := decodeStoredShape(field, value[key], key); !ok {
							matches = false
							break
						}
					}
				}
				if matches {
					return mcpResultJSON(id, v)
				}
			case []any:
				if branch.Type == "Arrays" {
					return mcpResultJSON(id, v)
				}
			}
		}
	}
	return jsJSON(v)
}

func mcpChecksSummary(checks []any) object {
	passed, pending := 0, 0
	failed := []any{}
	result := object{}
	for _, v := range checks {
		check := asObject(v)
		if check["placeholder"] == true {
			result["incomplete"] = true
			continue
		}
		switch check["status"] {
		case "failure", "cancelled":
			failed = append(failed, check["name"])
		case "pending", "action-required":
			pending++
		default:
			passed++
		}
	}
	result["passed"], result["pending"], result["failed"] = passed, pending, failed
	return result
}

func (s *Server) mcpConversation(ctx context.Context, ref, activity object, page mcpPullReadWindow) object {
	allThreads, allComments := arrayField(activity, "reviewThreads"), arrayField(activity, "comments")
	size, items := 0, 0
	fits := func(v any) bool {
		n := jsLength(jsJSON(v))
		if items != 0 && size+n > 32000 {
			return false
		}
		size += n
		items++
		return true
	}
	t, c := min(page.threads, len(allThreads)), min(page.comments, len(allComments))
	out := object{"nextCursor": nil, "truncated": page.comments >= 0 && activity["commentsTruncated"] == true || page.threads >= 0 && activity["reviewThreadsTruncated"] == true}
	if t >= 0 {
		var threads []any
		for ; t < len(allThreads); t++ {
			item := asObject(allThreads[t])
			if !page.resolved && item["isResolved"] == true {
				continue
			}
			if !fits(item) {
				break
			}
			threads = append(threads, item)
		}
		expanded := make([]any, len(threads))
		var wg sync.WaitGroup
		slots := make(chan struct{}, 4)
		for i, v := range threads {
			slots <- struct{}{}
			wg.Go(func() {
				defer func() { <-slots }()
				expanded[i] = s.mcpReadReviewThread(ctx, ref, asObject(v))
			})
		}
		wg.Wait()
		out["reviewThreads"] = expanded
	}
	if c >= 0 {
		rows := []any{}
		if t < 0 || t == len(allThreads) {
			for ; c < len(allComments) && fits(allComments[c]); c++ {
				raw := asObject(allComments[c])
				row := object{"author": asObject(raw["author"])["login"]}
				for _, k := range []string{"id", "kind", "body", "createdAt", "path", "reviewState"} {
					row[k] = raw[k]
				}
				rows = append(rows, row)
			}
		}
		out["comments"] = rows
	}
	if t >= 0 && t < len(allThreads) || c >= 0 && c < len(allComments) {
		cursor := object{"threads": nil, "comments": nil, "includeResolved": page.resolved}
		if t >= 0 {
			cursor["threads"] = t
		}
		if c >= 0 {
			cursor["comments"] = c
		}
		out["nextCursor"] = base64.RawURLEncoding.EncodeToString([]byte(orderedIdentityJSON(cursor, "threads", "comments", "includeResolved")))
	}
	return out
}

func (s *Server) mcpReadReviewThread(ctx context.Context, ref, thread object) object {
	all := slices.Clone(arrayField(thread, "comments"))
	cursor := str(thread, "nextCommentsCursor")
	for i := 0; cursor != "" && i < 4; i++ {
		input := maps.Clone(ref)
		input["threadId"], input["cursor"] = thread["id"], cursor
		page, err := s.readThreadComments(ctx, input)
		if err != nil {
			break
		}
		all = append(all, arrayField(page, "comments")...)
		cursor = str(page, "nextCursor")
	}
	rows := make([]any, 0, len(all))
	for _, v := range all {
		raw := asObject(v)
		rows = append(rows, object{"author": asObject(raw["author"])["login"], "body": raw["body"], "createdAt": raw["createdAt"]})
	}
	return object{"id": thread["id"], "path": thread["path"], "line": thread["line"], "isResolved": thread["isResolved"], "isOutdated": thread["isOutdated"], "comments": rows, "moreComments": cursor != ""}
}
