package server

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"sync"
)

func (s *Server) githubListingProjects(ctx context.Context, filter object) ([]githubProjectRoute, error) {
	routes, err := s.githubListingCheckouts(ctx, filter)
	return uniqueListingRepositories(routes), err
}

func uniqueListingRepositories(routes []githubProjectRoute) []githubProjectRoute {
	seen := make(map[string]bool, len(routes))
	out := make([]githubProjectRoute, 0, len(routes))
	for _, r := range routes {
		key := r.cursorKey()
		if !seen[key] {
			seen[key] = true
			out = append(out, r)
		}
	}
	return out
}

func (s *Server) githubListingCheckouts(ctx context.Context, filter object) ([]githubProjectRoute, error) {
	var projects []object
	projectID := str(filter, "projectId")
	ids, scoped := filter["projectIds"].([]any)
	if projectID == "" {
		var err error
		projects, err = filteredProjectRows(s.exportReaders, true, ids)
		if err != nil {
			return nil, pullProjectsError(err, "")
		}
	} else {
		project, err := projectFrom(s.exportReaders, projectID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, pullProjectsError(err, projectID)
		}
		if project != nil && project["deletedAt"] == nil {
			projects = []object{project}
		}
	}
	host := strings.ToLower(str(filter, "host"))
	var routes []githubProjectRoute
	for _, project := range projects {
		if projectID != "" && scoped && !slices.Contains(ids, project["id"]) {
			continue
		}
		route := s.githubProjectRoute(ctx, project)
		if route.host == "" || host != "" && host != route.host {
			continue
		}
		routes = append(routes, route)
	}
	return routes, ctx.Err()
}

// Results keep project or host order even when individual reads finish out of order.
func mapPullReads[T, U any](ctx context.Context, items []T, read func(T) U) []U {
	return mapPullReadsLimit(ctx, items, 12, read)
}

func mapPullReadsLimit[T, U any](ctx context.Context, items []T, limit int, read func(T) U) []U {
	out := make([]U, len(items))
	forEachPullRead(ctx, items, limit, func(i int, item T) { out[i] = read(item) })
	return out
}

func forEachPullRead[T any](ctx context.Context, items []T, limit int, read func(int, T)) {
	var wg sync.WaitGroup
	slots := make(chan struct{}, limit)
	for i, item := range items {
		select {
		case slots <- struct{}{}:
			wg.Go(func() {
				defer func() { <-slots }()
				read(i, item)
			})
		case <-ctx.Done():
			wg.Wait()
			return
		}
	}
	wg.Wait()
}
