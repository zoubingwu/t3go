package server

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
)

//go:embed mcp_issue_tools.json
var mcpIssueSchemas []byte

var mcpIssueTools = sync.OnceValue(func() []object {
	var tools []object
	if err := json.Unmarshal(mcpIssueSchemas, &tools); err != nil {
		panic(err)
	}
	return tools
})

func mcpIssueTool(name string) bool {
	return slices.ContainsFunc(mcpIssueTools(), func(tool object) bool { return tool["name"] == name })
}

func (s *Server) mcpIssue(ctx context.Context, caller mcpCaller, name string, args object) object {
	threadWrite := name == "link_issue" || name == "unlink_issue"
	write := threadWrite || name == "create_issue" || name == "comment_on_issue" || name == "set_issue_state"
	var thread, target object
	var limits queueCaller
	if write {
		var refusal *mcpRefusal
		thread, limits, refusal = s.mcpLinkCaller(ctx, caller, true)
		if refusal != nil {
			return mcpTextError(refusal.message)
		}
		if !threadWrite && limits.link != nil && limits.link["access"] != "full-access" {
			return mcpTextError("This work was started from " + rawString(limits.link, "label") + " through a linked environment, so it cannot start work here that is not its link's. A link paired with full access is not limited this way.")
		}
	}
	id := rawString(args, "threadId")
	if id == "" {
		id = caller.thread
	}
	if threadWrite || name == "list_thread_issues" {
		target = thread
		if id != "" && (target == nil || id != caller.thread) {
			var err error
			target, err = s.mcpCallingThread(ctx, id)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return mcpTextError("Could not change the issue link.")
			}
		}
		if threadWrite && id != caller.thread && target != nil && target["deletedAt"] == nil {
			if err := limits.permit(target, false); err != nil {
				return mcpTextError(err.Error())
			}
		}
	}
	if caller.thread == "" {
		return mcpTextError("MCP credential does not grant the issues capability.")
	}
	if threadWrite || name == "list_thread_issues" {
		if target == nil || target["deletedAt"] != nil {
			return mcpTextError("Thread " + id + " was not found.")
		}
		thread = target
	} else if thread == nil && args["projectId"] == nil {
		thread, _ = s.mcpCallingThread(ctx, caller.thread)
	}
	project := rawString(args, "projectId")
	if project == "" {
		project = rawString(thread, "projectId")
	}
	var result object
	var err error
	switch name {
	case "list_thread_issues":
		result = object{"issues": arrayField(thread, "issues")}
	case "list_issues", "create_issue":
		result, err = s.mcpIssueProjectAction(ctx, name, args, project)
	default:
		var ref object
		ref, err = s.mcpIssueTarget(ctx, args, project)
		if err == nil {
			if threadWrite {
				result, err = s.mcpThreadIssueChange(ctx, name, ref, id, &limits)
			} else {
				result, err = s.mcpIssueAction(ctx, name, args, ref)
			}
		}
	}
	if err != nil {
		return mcpTextError(workflowIssueError("", err).Error())
	}
	return mcpToolResult(mcpResultJSON(storageContracts.Roots["peer-result:"+name], result))
}

func (s *Server) mcpIssueScope(ctx context.Context, project string, args object) (object, error) {
	if project == "" {
		return nil, errors.New("Pass projectId: this MCP client is not running inside a T3 thread.")
	}
	groups, err := s.issueProjectRoutes(ctx, object{"projectId": project})
	if err != nil {
		return nil, err
	}
	if len(groups) == 0 || len(groups[0]) == 0 {
		return nil, errors.New("Project " + project + " was not found or has no issue tracker.")
	}
	routes := groups[0]
	route := routes[0]
	if named, ok := args["scope"].(string); ok {
		named = strings.Trim(named, jsWhitespace)
		i := slices.IndexFunc(routes, func(r githubProjectRoute) bool { return strings.EqualFold(named, r.repository) })
		if i < 0 {
			names := make([]string, 0, len(routes))
			for _, r := range routes {
				if !slices.Contains(names, r.repository) {
					names = append(names, r.repository)
				}
			}
			return nil, errors.New("Issue operation scope failed: This project does not track " + named + ". Use one of: " + strings.Join(names, ", ") + ".")
		}
		route = routes[i]
	} else if key := strings.ToLower(rawString(args, "key")); key != "" {
		for _, r := range routes {
			if strings.HasPrefix(key, strings.ToLower(r.repository)+"-") {
				route = r
				break
			}
		}
	}
	return object{"projectId": project, "tracker": "github", "host": route.host, "scope": route.repository}, nil
}

func (s *Server) mcpIssueTarget(ctx context.Context, args object, project string) (object, error) {
	if url, ok := args["url"].(string); ok {
		ref, err := s.resolveIssueURL(ctx, url, project)
		if err == nil {
			ref["url"] = url
		}
		return ref, err
	}
	if args["key"] == nil {
		return nil, errors.New("Pass either url, or key (with projectId when not running inside a T3 thread).")
	}
	ref, err := s.mcpIssueScope(ctx, project, args)
	if err == nil {
		ref["key"] = args["key"]
	}
	return ref, err
}

func mcpIssueActors(row object) object {
	out := maps.Clone(row)
	out["author"] = asObject(row["author"])["login"]
	for field, key := range map[string]string{"labels": "name", "assignees": "login"} {
		items := arrayField(row, field)
		values := make([]any, 0, len(items))
		for _, v := range items {
			values = append(values, asObject(v)[key])
		}
		out[field] = values
	}
	return out
}

func (s *Server) mcpIssueProjectAction(ctx context.Context, name string, args object, project string) (object, error) {
	ref, err := s.mcpIssueScope(ctx, project, args)
	if err != nil {
		return nil, err
	}
	if name == "create_issue" {
		in := maps.Clone(ref)
		in["title"], in["body"] = args["title"], rawString(args, "body")
		for _, k := range []string{"labels", "assignees"} {
			in[k] = append([]any{}, arrayField(args, k)...)
		}
		created, err := s.issueWrite(ctx, "create", in)
		if err != nil {
			return nil, err
		}
		maps.Copy(ref, asObject(created))
		return ref, nil
	}
	in := object{"projectId": project, "state": "open"}
	maps.Copy(in, args)
	page, cursorOrder, err := s.listIssuesWithCursorOrder(ctx, in)
	if err != nil {
		return nil, err
	}
	items := []any{}
	for _, v := range arrayField(page, "entries") {
		items = append(items, mcpIssueActors(asObject(v)))
	}
	cursors := asObject(page["nextCursors"])
	parts := make([]string, 0, len(cursorOrder))
	for _, key := range cursorOrder {
		parts = append(parts, jsJSON(key)+":"+jsJSON(cursors[key]))
	}
	return object{"issues": items, "errors": page["errors"], "nextCursors": json.RawMessage("{" + strings.Join(parts, ",") + "}")}, nil
}

func (s *Server) mcpIssueAction(ctx context.Context, name string, args, ref object) (object, error) {
	if name == "read_issue" {
		detail, err := s.issueDetail(ctx, ref)
		if err != nil {
			return nil, err
		}
		out := mcpIssueActors(detail)
		maps.Copy(out, ref)
		comments := []any{}
		for _, v := range arrayField(detail, "comments") {
			comment := maps.Clone(asObject(v))
			comment["author"] = asObject(comment["author"])["login"]
			comments = append(comments, comment)
		}
		out["comments"], out["commentsTruncated"] = comments, detail["commentsCursor"] != nil
		return out, nil
	}
	in := maps.Clone(ref)
	method := "comment"
	if name == "set_issue_state" {
		method = "setState"
		in["state"] = args["state"]
	} else {
		in["body"] = args["body"]
	}
	_, err := s.issueWrite(ctx, method, in)
	return ref, err
}
