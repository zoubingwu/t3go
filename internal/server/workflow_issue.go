package server

import (
	"context"
	"errors"
	"maps"
	"regexp"
	"strconv"
	"strings"

	weburl "github.com/nationallibraryofnorway/whatwg-url/url"
)

var githubIssueURLPath = regexp.MustCompile(`^/([^/]+/[^/]+)/issues/([0-9]+)(?:/|$)`)

func workflowIssueError(prefix string, err error) error {
	var f *rpcFailure
	if !errors.As(err, &f) {
		return errors.New(prefix + err.Error())
	}
	v := f.value
	if v["_tag"] == "IssueOperationError" {
		return errors.New(prefix + "Issue operation " + str(v, "operation") + " failed: " + str(v, "detail"))
	}
	switch v["reason"] {
	case "tool-missing":
		return errors.New(prefix + "The tool this tracker is read through is not installed or set up.")
	case "unauthenticated":
		return errors.New(prefix + "This tracker has no working credentials.")
	default:
		return errors.New(prefix + "Issues cannot be browsed for this project yet.")
	}
}

func workflowIssueAddress(address object) object {
	addr := object{"projectId": address["projectId"], "tracker": address["tracker"], "scope": address["scope"], "key": address["key"]}
	if host, ok := address["host"].(string); ok {
		addr["host"] = host
	}
	return addr
}

func workflowIssueReference(address, seen object) object {
	addr := workflowIssueAddress(address)
	keys := []any{addr["tracker"], rawString(addr, "host"), strings.ToLower(rawString(addr, "scope")), addr["key"]}
	return object{"kind": "issue", "key": jsJSON(keys), "address": addr, "title": rawString(seen, "title"), "url": seen["url"], "state": asObject(seen["state"])["category"]}
}

func (s *Server) resolveWorkflowIssue(ctx context.Context, address object) (object, error) {
	project, ok := address["project"].(string)
	if !ok {
		return address, nil
	}
	preferred, err := s.workflowProjectID(ctx, project)
	if err != nil {
		return nil, err
	}
	raw := rawString(address, "url")
	target, err := s.resolveIssueURL(ctx, raw, preferred)
	if err != nil {
		return nil, workflowIssueError("Could not find the issue at "+raw+": ", err)
	}
	return target, nil
}

func (s *Server) resolveIssueURL(ctx context.Context, raw, preferred string) (object, error) {
	fail := func(detail string) error {
		return &rpcFailure{object{"_tag": "IssueOperationError", "operation": "resolveUrl", "detail": detail}}
	}
	u, parseErr := weburl.Parse(raw)
	if parseErr != nil || u.Scheme() != "https" && u.Scheme() != "http" {
		return nil, fail("This is not a recognised issue URL.")
	}
	match := githubIssueURLPath.FindStringSubmatch(u.Pathname())
	if match == nil {
		return nil, fail("This is not a recognised issue URL.")
	}
	num, err := strconv.ParseUint(match[2], 10, 53)
	if err != nil || num == 0 {
		return nil, fail("This is not a recognised issue URL.")
	}
	groups, err := s.issueProjectRoutes(ctx, object{})
	if err != nil {
		return nil, err
	}
	// Exact host:port, ownership and project preference are successive choices.
	host, authority := strings.ToLower(u.Hostname()), strings.ToLower(u.Host())
	var best githubProjectRoute
	score := -1
	for _, group := range groups {
		for _, r := range group {
			if r.host != host && r.host != authority {
				continue
			}
			rank := 0
			if r.host == authority {
				rank += 4
			}
			if strings.EqualFold(r.repository, match[1]) {
				rank += 2
			}
			if r.project["id"] == preferred {
				rank++
			}
			if rank > score {
				best, score = r, rank
			}
		}
	}
	if score < 0 {
		if str(recognizeGitRemote(raw), "kind") != "github" {
			return nil, fail("This is not a recognised issue URL.")
		}
		return nil, fail("No project in T3 Code is on " + host + ". Add any " + host + " project to read its issues.")
	}
	scope := best.repository
	if !strings.EqualFold(scope, match[1]) {
		scope = strings.ToLower(match[1])
	}
	return object{"projectId": best.project["id"], "tracker": "github", "host": best.host, "scope": scope, "key": strconv.FormatUint(num, 10)}, nil
}

func (s *Server) workflowIssueStep(ctx context.Context, id, step, method string, args object) (any, error) {
	if method == "create" {
		project, err := s.workflowProjectID(ctx, rawString(args, "project"))
		if err != nil {
			return nil, err
		}
		groups, err := s.issueProjectRoutes(ctx, object{"projectId": project})
		if err != nil {
			return nil, workflowIssueError("Could not find the project's issue tracker: ", err)
		}
		if len(groups) == 0 || len(groups[0]) == 0 {
			return nil, errors.New("Could not find the project's issue tracker: Issues cannot be browsed for this project yet.")
		}
		route := groups[0][0]
		in := object{"projectId": project, "tracker": "github", "host": route.host, "scope": route.repository, "title": args["title"], "body": rawString(args, "body"), "labels": []any{}, "assignees": []any{}}
		for _, k := range []string{"labels", "assignees"} {
			if v, ok := args[k].([]any); ok {
				in[k] = v
			}
		}
		created, err := s.issueWrite(ctx, method, in)
		if err != nil {
			return nil, workflowIssueError("Could not file the issue: ", err)
		}
		result := asObject(created)
		in["key"] = result["key"]
		ref := workflowIssueReference(in, object{"title": in["title"], "url": result["url"], "state": object{"category": "open"}})
		s.noteWorkflowStepReference(ctx, id, step, ref)
		return result, nil
	}
	address := asObject(args["address"])
	in, err := s.resolveWorkflowIssue(ctx, address)
	if err != nil {
		return nil, err
	}
	if method == "read" {
		ref := workflowIssueAddress(in)
		detail, err := s.issueDetail(ctx, ref)
		if err != nil {
			return nil, workflowIssueError("Could not read the issue: ", err)
		}
		s.noteWorkflowStepReference(ctx, id, step, workflowIssueReference(in, detail))
		return detail, nil
	}
	reference := workflowIssueReference(in, object{"title": address["title"], "url": address["url"]})
	input := maps.Clone(asObject(reference["address"]))
	prefix := "Could not comment on the issue: "
	if method == "setState" {
		input["state"] = args["state"]
		prefix = "Could not change the issue's state: "
	} else {
		input["body"] = args["body"]
	}
	if _, err = s.issueWrite(ctx, method, input); err != nil {
		return nil, workflowIssueError(prefix, err)
	}
	s.noteWorkflowStepReference(ctx, id, step, reference)
	return nil, nil
}
