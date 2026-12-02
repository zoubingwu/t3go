package server

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	weburl "github.com/nationallibraryofnorway/whatwg-url/url"
)

func isMcpPullLinkWrite(name string) bool {
	switch name {
	case "link_pull_request", "link_pull_requests", "unlink_pull_request", "unlink_pull_requests":
		return true
	}
	return false
}

const invalidMcpPullURL = "This is not a recognised pull request URL. Pass repository and number instead."

type linkedPullTarget struct {
	key threadPullKey
	url string
}

func parseLinkedPullURL(raw string) (linkedPullTarget, bool) {
	raw = strings.Trim(raw, jsWhitespace)
	u, err := weburl.Parse(raw)
	if err != nil || u.Hostname() == "" || (u.Scheme() != "https" && u.Scheme() != "http") {
		return linkedPullTarget{}, false
	}
	match := githubPull.FindStringSubmatch(u.Pathname())
	if match == nil {
		return linkedPullTarget{}, false
	}
	number, err := strconv.ParseUint(match[2], 10, 53)
	if err != nil || number == 0 {
		return linkedPullTarget{}, false
	}
	return linkedPullTarget{pullKey(u.Hostname(), match[1], float64(number)), raw}, true
}

func (s *Server) resolveLinkedPull(ctx context.Context, project, args object) (linkedPullTarget, string) {
	return resolveLinkedPull(args, func() githubProjectRoute { return s.githubProjectRoute(ctx, project) })
}

func resolveLinkedPull(args object, projectRoute func() githubProjectRoute) (linkedPullTarget, string) {
	if raw := rawString(args, "url"); raw != "" {
		if target, ok := parseLinkedPullURL(raw); ok {
			return target, ""
		}
		return linkedPullTarget{}, invalidMcpPullURL
	}
	repo := strings.ToLower(strings.Trim(rawString(args, "repository"), jsWhitespace))
	number, ok := args["number"].(float64)
	if repo == "" || !ok {
		return linkedPullTarget{}, "Pass either url, or both repository and number."
	}
	route := projectRoute()
	if host := strings.ToLower(strings.Trim(rawString(args, "host"), jsWhitespace)); host != "" {
		if route.host == "" && host != "github.com" {
			return linkedPullTarget{}, "This thread's project is on a host with no known pull request URL shape. Pass url."
		}
		route.host = host
	}
	if route.host == "" {
		return linkedPullTarget{}, "This thread's project has no recognised remote. Pass host or url."
	}
	raw := mcpPullURL(route, repo, number)
	if raw == "" {
		return linkedPullTarget{}, "Pass repository as owner/repo, without the host."
	}
	return linkedPullTarget{pullKey(route.host, repo, number), raw}, ""
}

func (t linkedPullTarget) identity() object {
	return object{"host": t.key.host, "repository": t.key.repository, "number": t.key.number, "url": t.url}
}

func (s *Server) changeMcpPullLink(t linkedPullTarget, threadID, source string, limits *queueCaller) error {
	cmd := t.identity()
	action := "link"
	if source == "" {
		action = "unlink"
		delete(cmd, "url")
	} else {
		cmd["source"] = source
	}
	cmd["type"] = "thread.pull-request." + action
	if source == "created" {
		action = "create"
	}
	cmd["threadId"] = threadID
	cmd["commandId"] = "server:mcp-pr-" + action + ":" + threadID + ":" + uuid.NewString()
	_, err := s.changeThreadAs(cmd, limits)
	return err
}

type pullLinkGroup struct {
	Host       string    `json:"host"`
	Repository string    `json:"repository"`
	State      string    `json:"state,omitempty"`
	Numbers    []float64 `json:"numbers"`
}

type pullLinkGroups struct {
	values []pullLinkGroup
	index  map[[3]string]int
}

func newPullLinkGroups() pullLinkGroups {
	return pullLinkGroups{[]pullLinkGroup{}, make(map[[3]string]int)}
}

func (g *pullLinkGroups) add(key threadPullKey, state string) {
	group := [3]string{key.host, key.repository, state}
	i, ok := g.index[group]
	if !ok {
		i = len(g.values)
		g.index[group] = i
		g.values = append(g.values, pullLinkGroup{Host: key.host, Repository: key.repository, State: state})
	}
	g.values[i].Numbers = append(g.values[i].Numbers, key.number)
}

type mcpPullLinkWriter struct {
	s      *Server
	thread object
	limits queueCaller
}

func (w mcpPullLinkWriter) change(t linkedPullTarget, link bool) object {
	source, failure := "", "Could not unlink the pull request."
	if link {
		source, failure = "agent", "Could not link the pull request."
	}
	if err := w.s.changeMcpPullLink(t, rawString(w.thread, "id"), source, &w.limits); err != nil {
		var refusal *mcpRefusal
		if errors.As(err, &refusal) {
			failure = refusal.message
		}
		return mcpTextError(failure)
	}
	return nil
}

func (w mcpPullLinkWriter) report(out object) {
	if asObject(w.thread["lineage"])["relationshipToParent"] == "subagent" {
		out["next"] = childPRReport
	}
}

func (w mcpPullLinkWriter) single(ctx context.Context, args object, link bool) object {
	project, err := projectFrom(w.s.exportReaders, rawString(w.thread, "projectId"))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		if link {
			return mcpTextError("Could not link the pull request.")
		}
		return mcpTextError("Could not unlink the pull request.")
	}
	if project["deletedAt"] != nil {
		project = nil
	}
	t, message := w.s.resolveLinkedPull(ctx, project, args)
	if message != "" {
		return mcpTextError(message)
	}
	links := storedPullLinks(w.thread)
	i := pullLinkIndex(links, t.key)
	exists := i >= 0 && visiblePullLink(links[i])
	if link != exists {
		if failure := w.change(t, link); failure != nil {
			return failure
		}
	}
	out := t.identity()
	if !link {
		out["wasLinked"] = exists
		return mcpToolResult(orderedIdentityJSON(out, "host", "repository", "number", "wasLinked"))
	}
	out["alreadyLinked"] = exists
	w.report(out)
	return mcpToolResult(orderedIdentityJSON(out, "host", "repository", "number", "url", "alreadyLinked", "next"))
}

func (w mcpPullLinkWriter) linkBatch(urls []any) object {
	existing := map[threadPullKey]bool{}
	for _, raw := range storedPullLinks(w.thread) {
		if visiblePullLink(raw) {
			existing[storedPullKey(asObject(raw))] = true
		}
	}
	seen := map[threadPullKey]bool{}
	fresh, already := newPullLinkGroups(), newPullLinkGroups()
	var invalid []string
	for _, raw := range urls {
		url := strings.Trim(raw.(string), jsWhitespace)
		t, ok := parseLinkedPullURL(url)
		if !ok {
			invalid = append(invalid, url)
			continue
		}
		if seen[t.key] {
			continue
		}
		seen[t.key] = true
		if existing[t.key] {
			already.add(t.key, "")
			continue
		}
		if failure := w.change(t, true); failure != nil {
			return failure
		}
		fresh.add(t.key, "")
	}
	out := object{"linked": fresh.values, "alreadyLinked": already.values, "linkedCount": len(seen)}
	if len(invalid) > 0 {
		out["invalidUrls"] = invalid
	}
	w.report(out)
	return mcpToolResult(orderedIdentityJSON(out, "linked", "alreadyLinked", "linkedCount", "invalidUrls", "next"))
}

func (w mcpPullLinkWriter) unlinkBatch(states []any) object {
	groups := newPullLinkGroups()
	count, remaining := 0, 0
	for _, raw := range storedPullLinks(w.thread) {
		if !visiblePullLink(raw) {
			continue
		}
		link := asObject(raw)
		state := rawString(asObject(link["snapshot"]), "state")
		if !slices.Contains(states, any(state)) {
			remaining++
			continue
		}
		key := storedPullKey(link)
		if failure := w.change(linkedPullTarget{key: key}, false); failure != nil {
			return failure
		}
		groups.add(key, state)
		count++
	}
	return mcpToolResult(orderedIdentityJSON(object{"unlinked": groups.values, "unlinkedCount": count, "remaining": remaining}, "unlinked", "unlinkedCount", "remaining"))
}

func (s *Server) mcpPullLink(ctx context.Context, caller mcpCaller, name string, args object) object {
	thread, limits, refusal := s.mcpLinkCaller(ctx, caller, true)
	if refusal != nil {
		return mcpTextError(refusal.message)
	}
	targetID := strings.Trim(rawString(args, "threadId"), jsWhitespace)
	if targetID == "" {
		targetID = caller.thread
	}
	if thread == nil || targetID != caller.thread {
		var failure object
		thread, failure = s.readMcpForgeTargetThread(ctx, caller, targetID, "The operation could not be completed.")
		if failure != nil {
			return failure
		}
		if err := limits.permit(thread, false); err != nil {
			return mcpTextError(err.Error())
		}
	}
	w := mcpPullLinkWriter{s, thread, limits}
	switch name {
	case "watch_pull_request", "unwatch_pull_request":
		return w.setWatching(ctx, args, name)
	case "link_pull_requests":
		return w.linkBatch(arrayField(args, "urls"))
	case "unlink_pull_requests":
		return w.unlinkBatch(arrayField(args, "states"))
	default:
		return w.single(ctx, args, name == "link_pull_request")
	}
}
