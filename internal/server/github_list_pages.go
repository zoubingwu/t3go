package server

import (
	"context"
	"strings"
	"time"
)

type pullListPage struct {
	rows               []githubListRow
	truncated, listing bool
}

type pullListReadError struct {
	hint        string
	serverError bool
}

func (r githubDiscussionRequest) listConnection(ctx context.Context, name string, vars object, hint string) (object, *pullListReadError) {
	var status int
	body := object{"operationName": name, "query": storageContracts.GraphDocuments[name], "variables": vars}
	result, f := r.apiRequest(ctx, "", body, githubHTTPOptions{quota: githubQuotaOrdinary, typedGraphQL: true, status: &status})
	if f != nil {
		failure := &pullListReadError{serverError: status >= 500 && f.cause["name"] == "GitHubApiResponseError"}
		if f.cause["name"] == "GitHubApiNotFoundError" {
			failure.hint = hint
		}
		return nil, failure
	}
	decoded, ok := decodeStoredShape(storageContracts.Roots["GitHub"+name], result["data"], "")
	if !ok {
		return nil, &pullListReadError{}
	}
	page := asObject(decoded)
	if name == "PullRequestList" {
		return asObject(asObject(page["repository"])["pullRequests"]), nil
	}
	return asObject(page["search"]), nil
}

// The extra raw row distinguishes a full last page from a continuation.
// GitHub may include the previous time boundary again or return malformed nodes.
func (r githubDiscussionRequest) listPage(ctx context.Context, q pullListQuery, repos []string, cursors map[string]pullListCursor, across, listing bool, requested int, hint string) (pullListPage, *pullListReadError) {
	if _, ok := r.server.github.quota.providerLease(r.providerKey(), false); !ok {
		return pullListPage{}, &pullListReadError{}
	}
	before := cursors[strings.ToLower(repos[0])].before
	name := "PullRequestSearch"
	vars := object{"q": q.search(repos, before), "stacks": across && r.route.host == "github.com", "stats": !across, "after": nil}
	if vars["q"] == "" {
		return pullListPage{}, &pullListReadError{}
	}
	if listing {
		name = "PullRequestList"
		vars = r.repositoryVariables()
		states := map[string][]string{"all": {"OPEN", "CLOSED", "MERGED"}, "open": {"OPEN"}, "closed": {"CLOSED", "MERGED"}, "merged": {"MERGED"}}
		vars["states"], vars["after"], vars["stacks"], vars["stats"] = states[q.state], nil, false, true
	}
	page := pullListPage{listing: listing}
	visited := map[string]bool{}
	raw, duplicates := 0, 0
	for {
		size := min(100, max(1, requested-raw))
		vars["first"] = size
		conn, f := r.listConnection(ctx, name, vars, hint)
		if f != nil {
			return page, f
		}
		nodes := arrayField(conn, "nodes")
		raw += len(nodes)
		for _, v := range nodes {
			row, ok := decodeGithubListRow(r.route.host, v)
			if !ok || across && row.repository == "" {
				continue
			}
			repo := repos[0]
			if across {
				repo = row.repository
			}
			if c := cursors[strings.ToLower(repo)]; !listing && c.contains(row.entry) {
				duplicates++
				continue
			}
			if !listing || q.matches(row, true) {
				page.rows = append(page.rows, row)
			}
		}
		next := pageCursor(conn)
		if next == "" {
			break
		}
		if visited[next] || raw >= requested || across && len(nodes) < size {
			page.truncated = true
			break
		}
		visited[next] = true
		vars["after"] = next
	}
	if listing {
		if len(page.rows) < q.limit && raw >= requested && requested < max(1000, q.limit+1) {
			return r.listPage(ctx, q, repos, cursors, false, true, min(requested*2, max(1000, q.limit+1)), hint)
		}
		page.truncated = page.truncated || len(page.rows) > q.limit || raw >= requested
	} else {
		page.truncated = page.truncated || raw-duplicates > q.limit
	}
	page.rows = page.rows[:min(q.limit, len(page.rows))]
	return page, nil
}

func (r githubDiscussionRequest) listRepositoryPage(ctx context.Context, q pullListQuery, cursor pullListCursor) (pullListPage, *pullListReadError) {
	repos := []string{r.route.repository}
	cs := map[string]pullListCursor{strings.ToLower(r.route.repository): cursor}
	token, app, f := r.server.githubSelectedToken(ctx, r.route.host)
	if f != nil {
		return pullListPage{}, &pullListReadError{}
	}
	hint := ""
	if !app {
		r.pinned = token
		saved, _, _ := r.server.githubSettingsCredential(ctx, r.route.host)
		switch {
		case saved != "":
			hint = "Your saved GitHub token can't see it. Give it access, or change it in Settings → Source control & issues."
		case githubEnvToken(r.route.host) != "":
			hint = "The server's environment token can't see it. Give it access, or unset it."
		default:
			hint = "Your gh login can't see it. Give it access, or save a token in Settings → Source control & issues."
		}
	}
	page, fail := r.listPage(ctx, q, repos, cs, false, false, q.limit+1+cursor.seenCount(), hint)
	if cursor.before == "" && q.text == "" && (fail == nil && len(page.rows) == 0 || fail != nil && fail.serverError) {
		page, fail = r.listPage(ctx, q, repos, cs, false, true, q.limit+1, hint)
	}
	if fail == nil && r.route.host == "github.com" && len(page.rows) > 0 {
		r.enrichListStacks(ctx, page.rows)
	}
	return page, fail
}

func (r githubDiscussionRequest) enrichListStacks(ctx context.Context, rows []githubListRow) {
	var inputs []object
	var indices []int
	for i, row := range rows {
		if n := row.entry["number"].(float64); n > 0 && n <= 2147483647 && githubSummaryRepository.MatchString(r.route.repository) {
			inputs = append(inputs, r.variables(n))
			indices = append(indices, i)
		}
	}
	tickets, release := r.queueLookups("PullRequestStackMembership", inputs)
	defer release()
	for i, ticket := range tickets {
		select {
		case <-ticket.batch.done:
		case <-ctx.Done():
			return
		}
		if ticket.call.failure != nil {
			continue
		}
		v, ok := decodeStoredShape(storageContracts.Roots["GitHubPullRequestStackMembership"], ticket.call.row["data"], "")
		if !ok {
			continue
		}
		node := asObject(asObject(asObject(v)["repository"])["pullRequest"])
		if stack := pullStackMembership(node); stack != nil {
			rows[indices[i]].entry["stack"] = stack
		}
	}
}

func (r githubDiscussionRequest) searchCovered(ctx context.Context, q pullListQuery) bool {
	key := r.route.host + " " + strings.ToLower(r.route.repository)
	cache := &r.server.pullRevisions.lists.coverage
	covered, err := cache.get(ctx, key, 4096, func() (bool, time.Duration, error) {
		probe := pullListQuery{state: "all", viewer: q.viewer, limit: 1}
		page, f := r.listPage(ctx, probe, []string{r.route.repository}, nil, true, false, 2, "")
		if f != nil {
			return false, 0, errListCoverage
		}
		return len(page.rows) > 0, time.Hour, nil
	})
	return err == nil && covered
}
