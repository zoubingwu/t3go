package server

import (
	"context"
	"strings"
)

func guideCheckout(projects []object, preferred object, host, repo string) object {
	matches := func(p object) bool {
		identity := asObject(p["repositoryIdentity"])
		route := githubRouteFromIdentity(p, identity)
		if route.host == "" || !strings.EqualFold(route.host, host) {
			return false
		}
		if strings.EqualFold(route.repository, repo) {
			return true
		}

		origin := asObject(identity["origin"])
		forkHost, path, _ := strings.Cut(str(origin, "canonicalKey"), "/")
		canonicalHost, _, _ := strings.Cut(str(identity, "canonicalKey"), "/")
		return str(origin, "remoteUrl") != "" && forkHost == canonicalHost && strings.EqualFold(path, repo)
	}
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

func (s *Server) mcpReadPullGuide(ctx context.Context, caller mcpCaller, args object) object {
	projects, err := projectRows(s.exportReaders, true)
	if err != nil {
		return mcpTextError("Could not list the pull request.")
	}
	for _, p := range projects {
		s.enrichProject(p)
	}
	var preferred object
	if caller.thread != "" {
		thread, _ := s.mcpCallingThread(ctx, caller.thread)
		for _, p := range projects {
			if p["id"] == thread["projectId"] {
				preferred = p
				break
			}
		}
	}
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
		return mcpTextError(reason)
	}
	project := guideCheckout(projects, preferred, target.key.host, target.key.repository)
	own := project != nil
	if !own {
		project = preferred
	}
	missing := "No project in this environment is a checkout of " + target.key.repository + ", so its pull requests cannot be read here. Add one with t3_project_create."
	if project == nil {
		return mcpTextError(missing)
	}
	ref := target.identity()
	ref["projectId"] = project["id"]
	guide, err := s.pullReviewGuide(ctx, ref)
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
