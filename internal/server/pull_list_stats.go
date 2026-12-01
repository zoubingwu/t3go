package server

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"
)

type statsRef struct {
	project, repository string
	number              float64
}

type statsRowKey struct {
	listing uint64
	ref     pullSummaryKey
}

type wantedStat struct {
	statsRef
	key statsRowKey
}

type pullStatsPage struct {
	rows []object
	at   time.Time
}

type cachedStat struct {
	row object
	at  time.Time
}

type pullStatsCache struct {
	listing atomic.Uint64
	mu      sync.Mutex
	rows    pullCacheWindow[statsRowKey, cachedStat]
	batches pullReadMemoryCache[string, pullStatsPage]
}

func (s *Server) canonicalStats(ctx context.Context, refs []any) []wantedStat {
	type address struct{ project, host, repository string }
	routes := make(map[address]githubProjectRoute)
	result := make([]wantedStat, 0, len(refs))
	listing := s.pullRevisions.stats.listing.Load()
	for _, raw := range refs {
		input := asObject(raw)
		target := address{str(input, "projectId"), str(input, "host"), str(input, "repository")}
		route, found := routes[target]
		if !found {
			route, _ = s.resolvePullRoute(ctx, input, false)
			routes[target] = route
		}
		if route.project == nil {
			continue
		}
		number := input["number"].(float64)
		project := str(route.project, "id")
		key, _ := s.pullRevisions.summaries.lookup(pullRefScope(route, number), project, str(input, "expectedAccountId"), "")
		result = append(result, wantedStat{statsRef{project, route.repository, number}, statsRowKey{listing, key}})
	}
	return result
}

func (c *pullStatsCache) collect(refs []wantedStat) (rows []object, missing []wantedStat) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	seen := make(map[statsRowKey]bool)
	for _, ref := range refs {
		if stat, ok := c.rows.values[ref.key]; ok && now.Sub(stat.at) < time.Minute {
			rows = append(rows, stat.row)
		} else if !seen[ref.key] {
			seen[ref.key] = true
			missing = append(missing, ref)
		}
	}
	return rows, missing
}

func (c *pullStatsCache) record(refs []wantedStat, page pullStatsPage) {
	c.mu.Lock()
	defer c.mu.Unlock()
	found := make(map[statsRef]object, len(page.rows))
	for _, row := range page.rows {
		found[statsRef{str(row, "projectId"), strings.ToLower(str(row, "repository")), row["number"].(float64)}] = row
	}
	for _, ref := range refs {
		key := ref.statsRef
		key.repository = strings.ToLower(key.repository)
		if row := found[key]; row != nil {
			c.rows.put(ref.key, cachedStat{row, page.at}, 2048, true)
		}
	}
}

// Fresh batches follow the server's locale sort. Warm rows follow input order,
// including repeats. A recent empty batch also suppresses a repeat host read.
func (s *Server) pullListStats(ctx context.Context, input object) (object, error) {
	cache := &s.pullRevisions.stats
	rows, missing := cache.collect(s.canonicalStats(ctx, arrayField(input, "refs")))
	if len(missing) > 0 {
		order := collate.New(language.AmericanEnglish)
		sorted := slices.Clone(missing)
		sortKey := func(r wantedStat) string { return r.project + " " + r.repository + " " + jsJSON(r.number) }
		slices.SortStableFunc(sorted, func(a, b wantedStat) int { return order.CompareString(sortKey(a), sortKey(b)) })
		parts := []any{missing[0].key.listing}
		for _, ref := range sorted {
			parts = append(parts, []any{ref.project, ref.repository, ref.number, ref.key.ref.epoch})
		}
		page, err := cache.batches.get(ctx, jsJSON(parts), 32, func() (pullStatsPage, time.Duration, error) {
			stats, err := s.readListStats(ctx, sorted)
			return pullStatsPage{stats, time.Now()}, time.Minute, err
		})
		if err != nil {
			return nil, err
		}
		cache.record(missing, page)
		rows = append(rows, page.rows...)
	}
	values := make([]any, len(rows))
	for i, row := range rows {
		values[i] = row
	}
	out := object{"stats": values}
	shape := storageContracts.Roots["PullRequestListStatsResult"]
	if _, ok := decodeStoredShape(shape, out, ""); !ok {
		return nil, fmt.Errorf("Failed to encode response for RPC %q: %w", "pullRequests.listStats", settingShapeError(shape, out, "[\"value\"]"))
	}
	return out, nil
}

func (s *Server) readListStats(ctx context.Context, refs []wantedStat) ([]object, error) {
	projects, err := projectRows(s.exportReaders, true)
	if err != nil {
		return nil, pullProjectsError(err, "")
	}
	byProject := make(map[string]githubProjectRoute)
	seen := make(map[string]bool)
	for _, project := range projects {
		route := s.githubProjectRoute(ctx, project)
		key := route.host + "/" + strings.ToLower(route.repository)
		if route.host != "" && !seen[key] {
			byProject[str(project, "id")] = route
			seen[key] = true
		}
	}
	groups := make(map[string][]statsRef)
	var hosts []string
	wanted := make(map[statsRef]bool)
	for _, ref := range refs {
		route := byProject[ref.project]
		if route.host == "" || !strings.EqualFold(ref.repository, route.repository) {
			continue
		}
		ref.repository = route.repository
		if wanted[ref.statsRef] {
			continue
		}
		wanted[ref.statsRef] = true
		if groups[route.host] == nil {
			hosts = append(hosts, route.host)
		}
		groups[route.host] = append(groups[route.host], ref.statsRef)
	}
	var wg sync.WaitGroup
	slots := make(chan struct{}, 12)
	byHost := make([][]object, len(hosts))
	for i, host := range hosts {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			group := groups[host]
			r := githubDiscussionRequest{server: s, operation: "listStats", route: byProject[group[0].project]}
			byHost[i] = r.readHostStats(ctx, group)
		})
	}
	wg.Wait()
	return slices.Concat(byHost...), ctx.Err()
}

func (r githubDiscussionRequest) readHostStats(ctx context.Context, refs []statsRef) []object {
	const name = "PullRequestStats"
	if _, ok := r.server.github.quota.providerLease(r.providerKey(), false); !ok {
		return nil
	}
	inputs := make([]object, 0, len(refs))
	for _, ref := range refs {
		if ref.number > 2147483647 || !githubSummaryRepository.MatchString(ref.repository) {
			return nil
		}
		owner, repo, _ := strings.Cut(ref.repository, "/")
		inputs = append(inputs, object{"owner": owner, "name": repo, "number": ref.number})
	}
	tickets, release := r.queueLookups(name, inputs)
	defer release()
	// A refusal in any batch drops this host's rows immediately, even when a
	// different batch is waiting on GitHub. Other hosts finish independently.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	indices := make(map[*githubLookupBatch][]int)
	for i, ticket := range tickets {
		indices[ticket.batch] = append(indices[ticket.batch], i)
	}
	rows := make([]object, len(tickets))
	var wg sync.WaitGroup
	for batch, members := range indices {
		wg.Go(func() {
			select {
			case <-ctx.Done():
				return
			case <-batch.done:
			}
			for _, i := range members {
				row, ok := decodeListStat(tickets[i].call, refs[i])
				if !ok {
					cancel()
					return
				}
				rows[i] = row
			}
		})
	}
	wg.Wait()
	if ctx.Err() != nil {
		return nil
	}
	return slices.DeleteFunc(rows, func(row object) bool { return row == nil })
}

func decodeListStat(call *githubLookupCall, ref statsRef) (object, bool) {
	if call.failure != nil {
		return nil, call.failure.cause["name"] == "GitHubApiNotFoundError"
	}
	data, ok := decodeStoredShape(storageContracts.Roots["GitHubPullRequestStats"], call.row["data"], "")
	if !ok {
		return nil, false
	}
	pr := asObject(asObject(asObject(data)["repository"])["pullRequest"])
	if pr == nil {
		return nil, true
	}
	return object{"projectId": ref.project, "repository": ref.repository, "number": ref.number, "additions": pr["additions"], "deletions": pr["deletions"]}, true
}
