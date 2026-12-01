package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

type pullListingCache struct {
	pages         pullReadMemoryCache[string, object]
	viewerFlights pullReadMemoryCache[string, string]
	// Successful identities are shared by host across different project selections.
	viewers  map[string]listViewerIdentity
	coverage pullReadMemoryCache[string, bool]
}

type listViewerIdentity struct {
	login   string
	expires time.Time
}

var errListCoverage = errors.New("could not check GitHub search coverage")
var pullCursorPattern = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{1,9})?(?:Z|[+-]\d{2}:\d{2}))\|(\d{1,9})\|(\d{1,9}(?:,\d{1,9})*)?(?:\|[\w.:~+-]{1,128})?$`)

type pullListCursor struct {
	before    string
	delivered int
	seen      []float64
}

func (f *rpcFrame) normalizeListCursorKeys() string {
	if len(f.listCursorOrder) == 0 {
		return ""
	}
	values := asObject(f.Payload["cursors"])
	normalized := object{}
	for _, field := range f.listCursorOrder {
		name := strings.Trim(field.name, jsWhitespace)
		if name == "" {
			return "Expected a non-blank string\n  at " + settingPath("[\"cursors\"]", field.name)
		}
		normalized[name] = values[field.name]
	}
	f.Payload["cursors"] = normalized
	return ""
}

func decodePullCursors(raw object) (map[string]pullListCursor, error) {
	if raw == nil {
		return nil, nil
	}
	result := make(map[string]pullListCursor, len(raw))
	for key, v := range raw {
		parts := pullCursorPattern.FindStringSubmatch(v.(string))
		if parts == nil {
			return nil, &rpcFailure{object{"_tag": "PullRequestOperationError", "operation": "list", "detail": "The list could not be carried on from where it left off."}}
		}
		c := pullListCursor{before: parts[1]}
		c.delivered, _ = strconv.Atoi(parts[2])
		if parts[3] != "" {
			for _, s := range strings.Split(parts[3], ",") {
				n, _ := strconv.ParseFloat(s, 64)
				c.seen = append(c.seen, n)
			}
		}
		result[key] = c
	}
	return result, nil
}

func (c pullListCursor) contains(entry object) bool {
	return c.before == entry["updatedAt"] && slices.Contains(c.seen, entry["number"].(float64))
}

func (c pullListCursor) seenCount() int {
	set := make(map[float64]bool, len(c.seen))
	for _, v := range c.seen {
		set[v] = true
	}
	return len(set)
}

func (c pullListCursor) advance(boundary string, rows []githubListRow) pullListCursor {
	next := pullListCursor{before: boundary, delivered: c.delivered + len(rows)}
	add := func(num float64) {
		if !slices.Contains(next.seen, num) {
			next.seen = append(next.seen, num)
		}
	}
	if c.before == boundary {
		for _, n := range c.seen {
			add(n)
		}
	}
	for _, row := range rows {
		if row.entry["updatedAt"] == boundary {
			add(row.entry["number"].(float64))
		}
	}
	return next
}

func (c pullListCursor) encode() string {
	nums := make([]string, len(c.seen))
	for i, n := range c.seen {
		nums[i] = strconv.FormatFloat(n, 'f', -1, 64)
	}
	return c.before + "|" + strconv.Itoa(c.delivered) + "|" + strings.Join(nums, ",")
}

func (r githubProjectRoute) cursorKey() string { return r.host + " " + strings.ToLower(r.repository) }

type pullListBatch struct {
	key       string
	cursor    pullListCursor
	entries   []object
	failure   object
	truncated bool
}

func (r githubProjectRoute) listFailure(hint string) object {
	return object{"projectId": r.project["id"], "projectTitle": r.project["title"], "message": strings.TrimSpace(r.repository + " could not be read. " + hint)}
}

func (r githubProjectRoute) listBatch(page pullListPage, q pullListQuery, cursor pullListCursor, boundary string, observed int64) pullListBatch {
	b := pullListBatch{key: r.cursorKey(), truncated: page.truncated}
	if page.truncated && !page.listing && boundary != "" {
		b.cursor = cursor.advance(boundary, page.rows)
	}
	for _, row := range page.rows {
		if !q.matches(row, false) {
			continue
		}
		e := row.entry
		e["repository"], e["host"], e["provider"] = r.repository, r.host, "github"
		e["projectId"], e["projectTitle"], e["observedAt"] = r.project["id"], r.project["title"], float64(observed)
		e["viewerReviewRequested"] = !strings.EqualFold(str(asObject(e["author"]), "login"), q.viewer) && (row.requested(q.viewer) || !page.listing && q.involvement == "reviewing")
		b.entries = append(b.entries, e)
	}
	return b
}

func listBoundary(rows []githubListRow) string {
	oldest := ""
	for _, row := range rows {
		if v := rawString(row.entry, "updatedAt"); oldest == "" || v < oldest {
			oldest = v
		}
	}
	return oldest
}

func (r githubDiscussionRequest) singlePullList(ctx context.Context, q pullListQuery, c pullListCursor) pullListBatch {
	var entries []object
	var b pullListBatch
	for range 5 {
		at := time.Now().UnixMilli()
		page, f := r.listRepositoryPage(ctx, q, c)
		if f != nil {
			if b.key == "" {
				b.failure = r.route.listFailure(f.hint)
			}
			break
		}
		b = r.route.listBatch(page, q, c, listBoundary(page.rows), at)
		entries = append(entries, b.entries...)
		if q.filters == nil || b.cursor.before == "" || len(entries) >= q.limit {
			break
		}
		c = b.cursor
	}
	b.entries = entries
	return b
}

func (s *Server) readPullListGroup(ctx context.Context, q pullListQuery, routes []githubProjectRoute, cursors map[string]pullListCursor) []pullListBatch {
	repos := make([]string, len(routes))
	byRepo := make(map[string]pullListCursor, len(routes))
	count := min(q.limit+1, 100)
	for i, r := range routes {
		repos[i] = r.repository
		c := cursors[r.cursorKey()]
		byRepo[strings.ToLower(r.repository)] = c
		count += c.seenCount()
	}
	request := func(route githubProjectRoute) githubDiscussionRequest {
		return githubDiscussionRequest{server: s, operation: "list", route: route}
	}
	at := time.Now().UnixMilli()
	page, fail := request(routes[0]).listPage(ctx, q, repos, byRepo, true, false, count, "")
	rows := make(map[string][]githubListRow)
	for _, row := range page.rows {
		repo := strings.ToLower(row.repository)
		rows[repo] = append(rows[repo], row)
		s.pullRevisions.lists.coverage.store(routes[0].host+" "+repo, true, 4096, time.Hour, false)
	}
	boundary := listBoundary(page.rows)
	// Finish the coverage probes before issuing the individual repository reads.
	separate := mapPullReadsLimit(ctx, routes, 4, func(r githubProjectRoute) bool {
		if fail != nil {
			return true
		}
		if len(rows[strings.ToLower(r.repository)]) > 0 {
			return false
		}
		return cursors[r.cursorKey()].before == "" && page.truncated || !request(r).searchCovered(ctx, q)
	})
	indices := make([]int, len(routes))
	for i := range indices {
		indices[i] = i
	}
	return mapPullReads(ctx, indices, func(i int) pullListBatch {
		r := routes[i]
		c := cursors[r.cursorKey()]
		if separate[i] {
			return request(r).singlePullList(ctx, q, c)
		}
		repoRows := rows[strings.ToLower(r.repository)]
		return r.listBatch(pullListPage{rows: repoRows, truncated: page.truncated}, q, c, boundary, at)
	})
}

var githubListActions = []any{"merge", "ready", "draft", "close", "reopen", "delete-branch", "update-branch", "enable-auto-merge", "disable-auto-merge", "revert", "approve-workflows"}

func (s *Server) listViewer(ctx context.Context, host string, roots []string) (string, error) {
	c := &s.pullRevisions.lists
	flights := &c.viewerFlights
	flights.mu.Lock()
	held := c.viewers[host]
	flights.mu.Unlock()
	if time.Now().Before(held.expires) {
		return held.login, nil
	}
	if _, ok := s.github.quota.providerLease(host+"\x00", false); !ok {
		return "", githubPROperationError("list", "getViewer", pausedGitHub(host))
	}
	slices.Sort(roots)
	key := jsJSON([]any{host, roots})
	return flights.get(ctx, key, 32, func() (string, time.Duration, error) {
		var err error
		for range roots {
			var login string
			login, err = s.readListViewer(ctx, host)
			if err == nil {
				flights.mu.Lock()
				if c.viewers == nil {
					c.viewers = make(map[string]listViewerIdentity)
				}
				c.viewers[host] = listViewerIdentity{login, time.Now().Add(10 * time.Minute)}
				flights.mu.Unlock()
				return login, time.Second, nil
			}
			if ctx.Err() != nil {
				return "", 0, ctx.Err()
			}
		}
		return "", 0, err
	})
}

func (s *Server) readListViewer(ctx context.Context, host string) (string, error) {
	token, f := s.githubToken(ctx, host)
	if f != nil {
		return "", githubPROperationError("list", "getViewer", f)
	}
	id, err := s.routingIdentityWithToken(ctx, host, token)
	if e, ok := err.(*rpcFailure); ok {
		underlying := asObject(asObject(e.value["cause"])["cause"])
		return "", githubPROperationError("list", "getViewer", &githubFailure{str(underlying, "message"), underlying})
	}
	return id.viewer, err
}

type listHostResults struct {
	order     []string
	providers []any
	viewers   object
	failures  map[string]*rpcFailure
}

func (s *Server) listHosts(ctx context.Context, checkouts, routes []githubProjectRoute) (listHostResults, error) {
	refined := map[string][]any{}
	roots := map[string][]string{}
	for _, r := range checkouts {
		if r.refinedHost {
			refined[r.host] = append(refined[r.host], r.project["id"])
		}
		root := str(r.project, "workspaceRoot")
		if !slices.Contains(roots[r.host], root) {
			roots[r.host] = append(roots[r.host], root)
		}
	}
	var hosts []string
	counts := map[string]int{}
	for _, r := range routes {
		if counts[r.host] == 0 {
			hosts = append(hosts, r.host)
		}
		counts[r.host]++
	}
	type account struct {
		login string
		err   error
	}
	accounts := mapPullReads(ctx, hosts, func(host string) account {
		v, e := s.listViewer(ctx, host, roots[host])
		return account{v, e}
	})
	providers := []any{}
	viewers := object{}
	byHost := map[string]*rpcFailure{}
	for i, host := range hosts {
		a := accounts[i]
		p := object{"host": host, "kind": "github", "searchesOnHost": true, "actions": githubListActions, "projectCount": float64(counts[host]), "configured": a.login != "", "detail": nil}
		p["projectIds"] = nil
		if ids := refined[host]; ids != nil {
			p["projectIds"] = ids
		}
		if e, ok := a.err.(*rpcFailure); ok {
			byHost[host] = e
			p["detail"] = cmp.Or(str(e.value, "requirement"), str(e.value, "detail"))
		} else if a.err != nil {
			return listHostResults{}, a.err
		}
		if a.login != "" {
			viewers[host] = a.login
		}
		providers = append(providers, p)
	}
	return listHostResults{hosts, providers, viewers, byHost}, ctx.Err()
}

func (s *Server) readPullList(ctx context.Context, in object) (object, error) {
	cs, err := decodePullCursors(asObject(in["cursors"]))
	if err != nil {
		return nil, err
	}
	checkouts, err := s.githubListingCheckouts(ctx, in)
	if err != nil {
		return nil, err
	}
	routes := uniqueListingRepositories(checkouts)
	hostResults, err := s.listHosts(ctx, checkouts, routes)
	if err != nil {
		return nil, err
	}
	failures := []any{}
	type groupKey struct{ host, before string }
	var groups []groupKey
	grouped := map[groupKey][]githubProjectRoute{}
	selected := map[string]bool{}
	for _, r := range routes {
		c, ok := cs[r.cursorKey()]
		if cs != nil && !ok {
			continue
		}
		selected[r.host] = true
		if hostResults.viewers[r.host] == nil {
			failures = append(failures, r.listFailure(""))
			continue
		}
		key := groupKey{r.host, c.before}
		if grouped[key] == nil {
			groups = append(groups, key)
		}
		grouped[key] = append(grouped[key], r)
	}
	next := object{}
	out := object{"viewers": hostResults.viewers, "providers": hostResults.providers, "entries": []any{}, "errors": failures, "truncated": false, "nextCursors": next}
	if len(groups) == 0 {
		var blocking *rpcFailure
		for _, host := range hostResults.order {
			if e := hostResults.failures[host]; selected[host] && e != nil {
				if blocking == nil {
					blocking = e
				}
				if e.value["_tag"] == "PullRequestUnavailableError" {
					blocking = e
					break
				}
			}
		}
		if blocking != nil {
			fields := maps.Clone(blocking.value)
			delete(fields, "cause")
			fields["listResult"] = out
			return nil, &rpcFailure{fields}
		}
		return out, ctx.Err()
	}
	q := pullListQuery{state: str(in, "state"), involvement: str(in, "involvement"), text: str(in, "query"), filters: asObject(in["filters"]), limit: 99}
	if v, ok := in["limit"].(float64); ok {
		q.limit = int(v)
	}
	var chunks [][]githubProjectRoute
	for _, key := range groups {
		for chunk := range slices.Chunk(grouped[key], 100) {
			chunks = append(chunks, chunk)
		}
	}
	batches := mapPullReads(ctx, chunks, func(routes []githubProjectRoute) []pullListBatch {
		query := q
		query.viewer = str(hostResults.viewers, routes[0].host)
		return s.readPullListGroup(ctx, query, routes, cs)
	})
	var entries []object
	for _, group := range batches {
		for _, b := range group {
			if b.failure != nil {
				failures = append(failures, b.failure)
			}
			if b.cursor.before != "" {
				next[b.key] = b.cursor.encode()
			}
			if b.truncated {
				out["truncated"] = true
			}
			entries = append(entries, b.entries...)
		}
	}
	slices.SortStableFunc(entries, func(a, b object) int { return strings.Compare(str(b, "updatedAt"), str(a, "updatedAt")) })
	values := make([]any, len(entries))
	for i, e := range entries {
		values[i] = e
	}
	out["errors"], out["entries"] = failures, values
	return out, ctx.Err()
}

func (s *Server) pullList(ctx context.Context, in object) (object, error) {
	cache := &s.pullRevisions.lists
	in = maps.Clone(in)
	absent := func(_ string, v any) bool { return v == nil }
	maps.DeleteFunc(in, absent)
	if f := asObject(in["filters"]); f != nil {
		f = maps.Clone(f)
		maps.DeleteFunc(f, absent)
		in["filters"] = f
	}
	if ids, ok := in["projectIds"].([]any); ok {
		ids = slices.Clone(ids)
		slices.SortFunc(ids, func(a, b any) int { return strings.Compare(a.(string), b.(string)) })
		in["projectIds"] = ids
	}
	key := jsJSON([]any{s.pullRevisions.listing.Load(), in})
	out, err := cache.pages.get(ctx, key, 64, func() (object, time.Duration, error) {
		at := s.github.comments.refreshes.currentEpoch()
		v, e := s.readPullList(ctx, in)
		if e == nil {
			s.seedListPreviews(v, at)
		}
		return v, 30 * time.Second, e
	})
	if err != nil {
		return nil, err
	}
	shape := storageContracts.Roots["PullRequestListResult"]
	decoded, ok := decodeStoredShape(shape, out, "")
	if !ok {
		return nil, fmt.Errorf("Failed to encode response for RPC %q: %w", "pullRequests.list", settingShapeError(shape, out, "[\"value\"]"))
	}
	return asObject(decoded), nil
}

func (s *Server) seedListPreviews(v object, epoch int64) {
	entries := arrayField(v, "entries")
	for i := min(64, len(entries)) - 1; i >= 0; i-- {
		e := asObject(entries[i])
		r := githubDiscussionRequest{server: s, route: githubProjectRoute{host: str(e, "host"), repository: str(e, "repository"), project: object{"id": e["projectId"]}}}
		key, _ := r.memoryCacheKey(e)
		if s.github.comments.refreshes.currentEpoch() != epoch {
			return
		}
		pr := object{}
		for _, k := range []string{"projectId", "repository", "number", "title", "url", "author", "state", "isDraft", "createdAt"} {
			pr[k] = e[k]
		}
		s.pullRevisions.previews.store(key, pr, 128, pullDetailTTL(pr), true)
	}
}
