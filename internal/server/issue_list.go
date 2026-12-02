package server

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"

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
	routes, err := s.issueProjectRoutes(ctx, in)
	if err != nil {
		return nil, err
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
	viewers := object{}
	identities := map[string]issueViewer{}
	if involvement := str(in, "involvement"); involvement != "" && involvement != "all" {
		for _, r := range all {
			if _, ok := identities[r.host]; ok {
				continue
			}
			request := githubDiscussionRequest{server: s, route: r}
			reply, f := request.issueGraph(ctx, "getViewer", "IssueViewer", object{})
			var v issueViewer
			if f == nil {
				v.login = rawString(asObject(reply["viewer"]), "login")
				viewers[r.host] = v.login
			} else {
				v.failure = issueRequestFailure("getViewer", f)
			}
			identities[r.host] = v
		}
	}
	pages := mapPullReadsLimit(ctx, all, 4, func(r githubProjectRoute) issueScopePage {
		v := identities[r.host]
		if v.failure != nil {
			return issueScopePage{failure: v.failure}
		}
		request := githubDiscussionRequest{server: s, route: r}
		rows, next, f := request.searchIssues(ctx, in, v.login, cursors[r.cursorKey()])
		return issueScopePage{rows, next, f}
	})
	entries := []any{}
	failures := []any{}
	next := object{}
	usable := map[string]bool{}
	unusable := map[string]string{}
	for i, page := range pages {
		r := all[i]
		key := r.cursorKey()
		if f := page.failure; f != nil {
			title := str(r.project, "title")
			if forked[str(r.project, "id")] {
				title += " (" + r.repository + ")"
			}
			failures = append(failures, object{"projectId": r.project["id"], "projectTitle": title, "message": f.detail})
			if v := cursors[key]; v != nil {
				next[key] = v
			}
			if f.unusable {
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
		}
	}
	for host, msg := range unusable {
		if !usable[host] {
			byHost[host]["configured"], byHost[host]["detail"] = false, msg
		}
	}
	sortIssueEntries(entries, rawString(in, "sort"))
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	result := object{"viewers": viewers, "trackers": trackers, "scopes": scopes, "entries": entries, "errors": failures, "nextCursors": next}
	// Use the wire codec for the tracker rows, including its trimmed string fields.
	if v, ok := decodeStoredShape(storageContracts.Roots["IssueListResult"], result, ""); ok {
		return asObject(v), nil
	}
	return nil, fmt.Errorf("Failed to encode response for RPC %q", "issues.list")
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
