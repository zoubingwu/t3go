package server

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"sync"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"
)

var githubIssueCapabilities = object{"create": true, "edit": true, "comment": true, "labels": true, "assignees": true, "reactions": true, "templates": true, "linkedPullRequests": true, "events": true, "search": true}

func issueOrigin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
		return ""
	}
	host := strings.ToLower(u.Host)
	if u.Port() == "443" && u.Scheme == "https" || u.Port() == "80" && u.Scheme == "http" {
		host = strings.ToLower(u.Hostname())
	}
	return u.Scheme + "://" + host
}

func (s *Server) githubIssueScopes(ctx context.Context, p object) []githubProjectRoute {
	identity := asObject(p["repositoryIdentity"])
	if identity == nil {
		identity = s.resolveIdentity(ctx, rawString(p, "workspaceRoot"), false)
	}
	if identity["provider"] != "github" {
		return nil
	}
	host, _, _ := strings.Cut(str(identity, "canonicalKey"), "/")
	repo := str(identity, "displayName")
	if host == "" || repo == "" {
		return nil
	}
	primary := githubProjectRoute{project: p, host: host, repository: repo}
	out := []githubProjectRoute{primary}
	fork := asObject(identity["origin"])
	forkHost, path, _ := strings.Cut(str(fork, "canonicalKey"), "/")
	forkRepo := cmp.Or(str(fork, "displayName"), path)
	if forkHost != host || forkRepo == "" || strings.EqualFold(repo, forkRepo) {
		return out
	}
	if origin := issueOrigin(str(fork, "remoteUrl")); origin != "" {
		main := cmp.Or(issueOrigin(str(asObject(identity["locator"]), "remoteUrl")), issueOrigin(str(identity, "webUrl")))
		if main != "" && main != origin || main == "" && strings.SplitN(origin, "://", 2)[1] != host {
			return out
		}
	}
	primary.repository = forkRepo
	return append(out, primary)
}

type issueScopePage struct {
	route   githubProjectRoute
	viewer  string
	items   []object
	next    any
	failure *issueFailure
}
type issueViewer struct {
	login   string
	failure *issueFailure
}

func (s *Server) issueProjectRoutes(ctx context.Context, in object) ([][]githubProjectRoute, error) {
	var ids []any
	if id, ok := in["projectId"].(string); ok {
		ids = []any{id}
	}
	projects, err := filteredProjectRows(s.exportReaders, true, ids)
	if err != nil {
		e := pullProjectsError(err, str(in, "projectId")).(*rpcFailure)
		v := maps.Clone(e.value)
		v["_tag"] = "IssueOperationError"
		return nil, &rpcFailure{v}
	}
	excluded := arrayField(in, "excludeProjectIds")
	projects = slices.DeleteFunc(projects, func(p object) bool { return slices.Contains(excluded, p["id"]) })
	return mapPullReadsLimit(ctx, projects, 4, func(p object) []githubProjectRoute { return s.githubIssueScopes(ctx, p) }), nil
}

func (s *Server) listIssues(ctx context.Context, in object) (object, error) {
	page, _, err := s.listIssuesWithCursorOrder(ctx, in)
	return page, err
}

func (s *Server) listIssuesWithCursorOrder(ctx context.Context, in object) (object, []string, error) {
	routes, err := s.issueProjectRoutes(ctx, in)
	if err != nil {
		return nil, nil, err
	}
	host := strings.ToLower(str(in, "host"))
	trackers := []any{}
	byHost := map[string]object{}
	scopes := []any{}
	var all []githubProjectRoute
	unique := map[string]bool{}
	forked := map[string]bool{}
	for _, group := range routes {
		if len(group) == 0 {
			continue
		}
		r := group[0]
		tracker := byHost[r.host]
		if tracker == nil {
			tracker = object{"tracker": "github", "host": r.host, "projectCount": float64(0), "capabilities": githubIssueCapabilities, "configured": true, "detail": nil}
			byHost[r.host] = tracker
			trackers = append(trackers, tracker)
		}
		tracker["projectCount"] = tracker["projectCount"].(float64) + 1
		if host != "" && host != r.host {
			continue
		}
		forked[str(r.project, "id")] = len(group) > 1
		for _, r := range group {
			if unique[r.cursorKey()] {
				continue
			}
			unique[r.cursorKey()] = true
			all = append(all, r)
			scopes = append(scopes, object{"projectId": r.project["id"], "tracker": "github", "host": r.host, "scope": r.repository})
		}
	}
	cursors := asObject(in["cursors"])
	if cursors != nil {
		all = slices.DeleteFunc(all, func(r githubProjectRoute) bool { return cursors[r.cursorKey()] == nil })
	}
	pages := s.readIssuePages(ctx, all, in, cursors)
	viewers := object{}
	entries := []any{}
	failures := []any{}
	next := object{}
	var cursorOrder []string
	usable := map[string]bool{}
	unusable := map[string]string{}
	for _, page := range pages {
		r := page.route
		if page.viewer != "" {
			viewers[r.host] = page.viewer
		}
		key := r.cursorKey()
		if f := page.failure; f != nil {
			title := str(r.project, "title")
			if forked[str(r.project, "id")] {
				title += " (" + r.repository + ")"
			}
			failures = append(failures, object{"projectId": r.project["id"], "projectTitle": title, "message": f.detail})
			if v := cursors[key]; v != nil {
				next[key] = v
				cursorOrder = append(cursorOrder, key)
			}
			if f.reason == "missing-tool" || f.reason == "unauthenticated" {
				unusable[r.host] = f.detail
			} else {
				usable[r.host] = true
			}
			continue
		}
		usable[r.host] = true
		for _, entry := range page.items {
			entries = append(entries, entry)
		}
		if page.next != nil {
			next[key] = page.next
			cursorOrder = append(cursorOrder, key)
		}
	}
	for host, msg := range unusable {
		if !usable[host] {
			byHost[host]["configured"], byHost[host]["detail"] = false, msg
		}
	}
	sortIssueEntries(entries, rawString(in, "sort"))
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	result := object{"viewers": viewers, "trackers": trackers, "scopes": scopes, "entries": entries, "errors": failures, "nextCursors": next}
	return result, cursorOrder, nil
}

func (s *Server) issueListRPC(ctx context.Context, in object) (object, error) {
	result, err := s.listIssues(ctx, in)
	if err != nil {
		return nil, err
	}
	shape := storageContracts.Roots["IssueListResult"]
	if v, ok := decodeStoredShape(shape, result, ""); ok {
		return asObject(v), nil
	}
	return nil, fmt.Errorf("Failed to encode response for RPC %q: %w", "issues.list", settingShapeError(shape, result, "[\"value\"]"))
}

func (s *Server) readIssuePages(ctx context.Context, routes []githubProjectRoute, in, cursors object) []issueScopePage {
	// Scopes sharing a host also share the viewer lookup, including its failure.
	viewers := map[string]func() issueViewer{}
	if involvement := str(in, "involvement"); involvement != "" && involvement != "all" {
		for _, r := range routes {
			if viewers[r.host] != nil {
				continue
			}
			viewers[r.host] = sync.OnceValue(func() issueViewer {
				request := githubDiscussionRequest{server: s, route: r}
				reply, f := request.issueGraph(ctx, "IssueViewer", object{})
				if f != nil {
					return issueViewer{failure: issueRequestFailure("getViewer", f)}
				}
				return issueViewer{login: rawString(asObject(reply["viewer"]), "login")}
			})
		}
	}
	var mu sync.Mutex
	var completed []issueScopePage
	forEachPullRead(ctx, routes, 4, func(_ int, r githubProjectRoute) {
		var v issueViewer
		if viewer := viewers[r.host]; viewer != nil {
			v = viewer()
		}
		page := issueScopePage{route: r, viewer: v.login, failure: v.failure}
		if page.failure == nil {
			request := githubDiscussionRequest{server: s, route: r}
			page.items, page.next, page.failure = request.searchIssues(ctx, in, v.login, cursors[r.cursorKey()])
		}
		mu.Lock()
		completed = append(completed, page)
		mu.Unlock()
	})
	return completed
}

func sortIssueEntries(entries []any, sort string) {
	field := "updatedAt"
	if sort == "created" {
		field = "createdAt"
	}
	order := collate.New(language.AmericanEnglish)
	slices.SortStableFunc(entries, func(a, b any) int {
		left, right := rawString(asObject(a), field), rawString(asObject(b), field)
		l, lok := legacyTime(left)
		r, rok := legacyTime(right)
		if lok != rok {
			if lok {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(r, l); c != 0 {
			return c
		}
		return order.CompareString(right, left)
	})
}
