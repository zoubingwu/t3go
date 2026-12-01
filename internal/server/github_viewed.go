package server

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
)

func (s *Server) pullViewedFiles(ctx context.Context, input object) (object, error) {
	r, err := s.cachedPullReader(ctx, "filesViewed", input)
	if err != nil {
		return nil, err
	}
	key, _ := r.memoryCacheKey(input)
	result, err := s.pullRevisions.viewed.get(ctx, key, 128, func() (object, time.Duration, error) {
		files := []object{}
		truncated, err := r.pullFilePages(ctx, input["number"], "PullRequestFilesViewed", "getFilesViewed", func(path string, node object) {
			state := strings.ToLower(str(node, "viewerViewedState"))
			if state != "viewed" && state != "dismissed" {
				state = "unviewed"
			}
			files = append(files, object{"path": path, "state": state})
		})
		return object{"files": files, "truncated": truncated}, 15 * time.Second, err
	})
	if err != nil {
		return nil, err
	}
	for i, file := range result["files"].([]object) {
		if jsLength(rawString(file, "path")) > 4096 {
			return nil, fmt.Errorf("Failed to encode response for RPC %q: Expected a value with a length of at most 4096\n  at [\"value\"][\"files\"][%d][\"path\"]", "pullRequests.filesViewed", i)
		}
	}
	return result, nil
}

type viewedToggle struct {
	nodeID string
	path   string
	viewed bool
}

func (s *Server) setPullViewedFiles(ctx context.Context, input object) error {
	r, err := s.pullRequestReader(ctx, "setFilesViewed", input)
	if err != nil {
		return err
	}
	files := arrayField(input, "files")
	defer func() {
		s.pullRevisions.invalidateViewed(pullRefScope(r.route, input["number"]))
		steps := int64(1)
		if slices.ContainsFunc(files, func(v any) bool {
			file := asObject(v)
			return file["viewed"] == true && file["revision"] != nil
		}) {
			steps++
		}
		s.github.comments.refreshes.advance(steps, false)
	}()
	if len(files) == 0 {
		return nil
	}
	id, err := r.nodeID(ctx, r.variables(input["number"]))
	if err != nil {
		return err
	}
	toggles := make([]viewedToggle, 0, len(files))
	for _, v := range files {
		file := asObject(v)
		toggles = append(toggles, viewedToggle{id, rawString(file, "path"), file["viewed"] == true})
	}
	return r.queueViewed(ctx, toggles)
}
