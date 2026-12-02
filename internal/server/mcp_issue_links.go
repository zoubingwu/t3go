package server

import (
	"context"
	"errors"
	"maps"
	"slices"

	"github.com/google/uuid"
)

func (s *Server) mcpIssueMetadata(ctx context.Context, ref object) (object, error) {
	r, _, err := s.issueRoute(ctx, ref)
	if err != nil {
		return nil, err
	}
	const method, op = "detail", "getIssue"
	if !validIssueRepository(r.route.repository) {
		return nil, issueTrackerError(method, op, "failed", "A repository was named that GitHub cannot address.", nil, 0)
	}
	vars, err := r.issueVariables(method, op, rawString(ref, "key"))
	if err != nil {
		return nil, err
	}
	var retry float64
	reply, f := r.issueGraphRead(ctx, "IssueLinkMetadata", vars, githubHTTPOptions{quota: githubQuotaOrdinary, retryAt: &retry})
	if f != nil {
		return nil, issueGitHubError(method, op, f, retry)
	}
	row := asObject(asObject(reply["repository"])["issue"])
	if row == nil {
		return nil, missingGitHubIssue(method, op)
	}
	return object{"url": row["url"], "displayKey": "#" + jsJSON(row["number"]), "title": row["title"]}, nil
}

func (s *Server) mcpThreadIssueChange(ctx context.Context, name string, ref object, id string, limits *queueCaller) (object, error) {
	link := name == "link_issue"
	cmd := maps.Clone(ref)
	action := "unlink"
	if link {
		meta, err := s.mcpIssueMetadata(ctx, ref)
		if err != nil {
			return nil, err
		}
		action = "link"
		if ref["url"] == nil {
			ref["url"] = meta["url"]
		}
		cmd["displayKey"], cmd["title"], cmd["source"], cmd["url"] = meta["displayKey"], meta["title"], "agent", ref["url"]
	} else {
		delete(cmd, "projectId")
		delete(cmd, "url")
	}
	lock := s.lockQueue(id)
	defer lock.Unlock()
	thread, err := s.mcpCallingThread(ctx, id)
	if err != nil || thread == nil || thread["deletedAt"] != nil {
		return nil, errors.New("Could not change the issue link.")
	}
	key := threadIssueKey(ref)
	links := arrayField(thread, "issues")
	i := slices.IndexFunc(links, func(v any) bool { return threadIssueKey(asObject(v)) == key })
	if link {
		ref["alreadyLinked"] = i >= 0
	} else {
		ref["wasLinked"] = i >= 0
		if i >= 0 {
			ref["url"] = asObject(links[i])["url"]
		}
	}
	if link == (i >= 0) {
		return ref, nil
	}
	cmd["type"], cmd["threadId"], cmd["commandId"] = "thread.issue."+action, id, "server:thread-issue-"+action+":"+id+":"+uuid.NewString()
	if _, err = s.changeThreadAs(cmd, limits); err != nil {
		var refusal *mcpRefusal
		if errors.As(err, &refusal) {
			return nil, refusal
		}
		return nil, errors.New("Could not change the issue link.")
	}
	return ref, nil
}
