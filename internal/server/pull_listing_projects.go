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
	seen := make(map[string]bool)
	for _, project := range projects {
		if projectID != "" && scoped && !slices.Contains(ids, project["id"]) {
			continue
		}
		route := s.githubProjectRoute(ctx, project)
		key := route.host + "/" + strings.ToLower(route.repository)
		if route.host == "" || seen[key] || host != "" && host != route.host {
			continue
		}
		routes = append(routes, route)
		seen[key] = true
	}
	return routes, ctx.Err()
}

// Results keep project or host order even when individual reads finish out of order.
func mapPullReads[T, U any](ctx context.Context, items []T, read func(T) U) []U {
	out := make([]U, len(items))
	var wg sync.WaitGroup
	slots := make(chan struct{}, 12)
	for i, item := range items {
		select {
		case slots <- struct{}{}:
			wg.Go(func() {
				defer func() { <-slots }()
				out[i] = read(item)
			})
		case <-ctx.Done():
			wg.Wait()
			return out
		}
	}
	wg.Wait()
	return out
}
