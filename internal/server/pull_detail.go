package server

import (
	"context"
	"fmt"
	"maps"
	"time"
)

func checkedPullResponse(method, schema string, v object) (object, error) {
	shape := storageContracts.Roots[schema]
	if out, ok := decodeStoredShape(shape, v, ""); ok {
		return asObject(out), nil
	}
	return nil, fmt.Errorf("Failed to encode response for RPC %q: %w", "pullRequests."+method, settingShapeError(shape, v, "[\"value\"]"))
}

func remainingChecksTTL(v object) time.Duration {
	return max(0, time.Until(time.UnixMilli(int64(summaryObservation(v))).Add(15*time.Second)))
}

func (s *Server) pullChecks(ctx context.Context, input object) (object, error) {
	r, err := s.cachedPullReader(ctx, "checks", input)
	if err != nil {
		return nil, err
	}
	key, _ := r.memoryCacheKey(input)
	out, err := s.pullRevisions.checks.get(ctx, key, 128, func() (object, time.Duration, error) {
		checks, err := r.readChecks(ctx, input["number"])
		if err != nil {
			return nil, 0, err
		}
		return checks, remainingChecksTTL(checks), nil
	})
	if err != nil {
		return nil, err
	}
	return checkedPullResponse("checks", "PullRequestChecks", out)
}

func (r githubDiscussionRequest) cachedDetail(ctx context.Context, input object, key pullSummaryKey) (object, error) {
	cache := &r.server.pullRevisions
	v, err := cache.details.get(ctx, key, 128, func() (object, time.Duration, error) {
		statsKey := statsRowKey{cache.listing.Load(), key}
		if r.pinned == "" {
			statsKey.ref.credential = ""
		}
		v, checks, err := r.readDetail(ctx, input)
		if err != nil {
			return nil, 0, err
		}
		cache.checks.store(key, checks, 128, remainingChecksTTL(checks), true)
		stat := object{}
		for _, k := range []string{"projectId", "repository", "number", "additions", "deletions"} {
			stat[k] = v[k]
		}
		cache.stats.mu.Lock()
		cache.stats.rows.put(statsKey, cachedStat{stat, time.Now()}, 2048, true)
		cache.stats.mu.Unlock()
		return v, pullDetailTTL(v), nil
	})
	if err != nil {
		return nil, err
	}
	changed := cache.summaries.recordDetail(key, v)
	if changed && r.route.host != "" {
		r.server.pullReports.request(pullKey(r.route.host, r.route.repository, input["number"].(float64)))
	}
	return v, nil
}

func (s *Server) pullDetail(ctx context.Context, input object) (object, error) {
	r, err := s.cachedPullReader(ctx, "detail", input)
	if err != nil {
		return nil, err
	}
	r.opened = true
	return r.detail(ctx, input)
}

func (r githubDiscussionRequest) detail(ctx context.Context, input object) (object, error) {
	s := r.server
	key, _ := r.memoryCacheKey(input)
	c := &s.pullRevisions.summaries
	c.mu.Lock()
	held := c.details.values[key]
	c.mu.Unlock()
	if held != nil && input["allowStale"] != false {
		go r.cachedDetail(s.ctx, input, key)
		return checkedPullResponse("detail", "PullRequestDetail", held)
	}
	v, err := r.cachedDetail(ctx, input, key)
	if err != nil {
		return nil, err
	}
	return checkedPullResponse("detail", "PullRequestDetail", v)
}

func (c *pullSummaryCache) recordDetail(key pullSummaryKey, v object) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.details.put(key, v, 128, true)
	if v["state"] == "merged" {
		if _, exists := c.merged.values[key.scope]; !exists {
			epoch, ok := c.projects.values[str(v, "projectId")]
			if !ok {
				epoch = c.projectFloor
			}
			c.merged.put(key.scope, epoch, 2048, false)
		}
	}
	prev := c.held.values[key]
	if supersedesPullReading(prev, v) {
		summary := maps.Clone(prev)
		if summary == nil {
			summary = object{}
		}
		for _, field := range []string{"provider", "projectId", "repository", "number", "title", "url", "state", "isDraft", "author", "additions", "deletions", "changedFiles", "mergeability", "headBranch", "baseBranch", "closedAt", "mergedAt", "updatedAt", "observedAt"} {
			summary[field] = v[field]
		}
		c.held.put(key, summary, 128, true)
	}
	last := c.states.values[key.scope]
	if !supersedesPullReading(last, v) {
		return false
	}
	state := object{"state": v["state"], "isDraft": v["isDraft"], "updatedAt": v["updatedAt"], "observedAt": v["observedAt"]}
	c.states.put(key.scope, state, 2048, true)
	return last["state"] != v["state"] || last["isDraft"] != v["isDraft"]
}
