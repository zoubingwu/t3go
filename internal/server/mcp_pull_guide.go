package server

import (
	"context"
	"strings"
)

func guideLocator(p object, host, repo string) object {
	identity := asObject(p["repositoryIdentity"])
	route := githubRouteFromIdentity(p, identity)
	if route.host == "" || !strings.EqualFold(route.host, host) {
		return nil
	}
	if strings.EqualFold(route.repository, repo) {
		return asObject(identity["locator"])
	}
	origin := asObject(identity["origin"])
	forkHost, path, _ := strings.Cut(str(origin, "canonicalKey"), "/")
	canonicalHost, _, _ := strings.Cut(str(identity, "canonicalKey"), "/")
	if remote := str(origin, "remoteUrl"); remote != "" && forkHost == canonicalHost && strings.EqualFold(path, repo) {
		return object{"remoteName": "origin", "remoteUrl": remote}
	}
	return nil
}

func guideCheckout(projects []object, preferred object, host, repo string) object {
	matches := func(p object) bool { return guideLocator(p, host, repo) != nil }
	if preferred != nil && matches(preferred) {
		return preferred
	}
	for _, p := range projects {
		if matches(p) {
			return p
		}
	}
	return nil
}

type guideProjects struct {
	known     []object
	preferred object
}

func (s *Server) guideProjects(thread object) (guideProjects, error) {
	projects, err := projectRows(s.exportReaders, true)
	var preferred object
	for _, p := range projects {
		s.enrichProject(p)
		if p["id"] == thread["projectId"] {
			preferred = p
		}
	}
	return guideProjects{projects, preferred}, err
}

func (p guideProjects) locate(args object) (linkedPullTarget, object, string) {
	projects, preferred := p.known, p.preferred
	urlProject := preferred
	if args["url"] == nil && args["host"] != nil && args["repository"] != nil {
		if own := guideCheckout(projects, preferred, str(args, "host"), str(args, "repository")); own != nil {
			urlProject = own
		}
	}
	target, reason := resolveLinkedPull(args, func() githubProjectRoute {
		return githubRouteFromIdentity(urlProject, asObject(urlProject["repositoryIdentity"]))
	})
	if reason != "" {
		return target, nil, reason
	}
	return target, guideCheckout(projects, preferred, target.key.host, target.key.repository), ""
}

func (s *Server) mcpReadPullGuide(ctx context.Context, caller mcpCaller, args object) object {
	var thread object
	if caller.thread != "" {
		thread, _ = s.mcpCallingThread(ctx, caller.thread)
	}
	projects, err := s.guideProjects(thread)
	if err != nil {
		return mcpTextError("Could not list the pull request.")
	}
	target, project, reason := projects.locate(args)
	if reason != "" {
		return mcpTextError(reason)
	}
	own := project != nil
	if !own {
		project = projects.preferred
	}
	missing := "No project in this environment is a checkout of " + target.key.repository + ", so its pull requests cannot be read here. Add one with t3_project_create."
	if project == nil {
		return mcpTextError(missing)
	}
	ref := target.identity()
	ref["projectId"] = project["id"]
	guide, _, err := s.reviewGuideRequest(ctx, ref, false)
	if err != nil {
		if e, ok := err.(*rpcFailure); ok {
			if !own && (e.value["reason"] == "provider-unsupported" || e.value["reason"] == "repository-without-project") {
				return mcpTextError(missing)
			}
			if detail, ok := e.value["detail"].(string); ok {
				return mcpTextError(detail)
			}
		}
		return mcpPullFailure(err)
	}
	result := target.identity()
	for k, v := range guide {
		result[k] = v
	}
	stored := asObject(guide["guide"])
	result["stale"] = stored != nil && guide["currentHeadSha"] != nil && stored["headSha"] != guide["currentHeadSha"]
	return mcpToolResult(mcpResultJSON(storageContracts.Roots["peer-result:read_pull_request_guide"], result))
}

func (s *Server) mcpWritePullGuides(ctx context.Context, thread, args object) object {
	projects, err := s.guideProjects(thread)
	if err != nil {
		return mcpTextError("Could not list the pull request.")
	}
	guides := mapPullReadsLimit(ctx, arrayField(args, "pullRequests"), 4, func(v any) object {
		input := asObject(v)
		target, project, reason := projects.locate(input)
		if reason != "" {
			number, _ := input["number"].(float64)
			return object{"host": str(input, "host"), "repository": str(input, "repository"), "number": number, "url": str(input, "url"), "outcome": "failed", "detail": reason}
		}
		result := target.identity()
		result["outcome"] = "failed"
		if project == nil {
			result["detail"] = "No project in this environment is a checkout of " + target.key.repository + ", so its pull requests cannot be read here. Add one with t3_project_create."
			return result
		}
		ref := target.identity()
		ref["projectId"] = project["id"]
		_, started, err := s.reviewGuideRequest(ctx, ref, true)
		if err != nil {
			result["detail"] = guideFailureDetail(err)
			return result
		}
		result["outcome"], result["detail"] = "running", nil
		if started {
			result["outcome"] = "started"
		}
		return result
	})
	values := make([]any, len(guides))
	for i, g := range guides {
		values[i] = g
	}
	return mcpToolResult(mcpResultJSON(storageContracts.Roots["peer-result:write_pull_request_guides"], object{"guides": values}))
}
