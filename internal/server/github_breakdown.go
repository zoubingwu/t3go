package server

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

var generatedFileNames = strings.Fields("bun.lock bun.lockb cargo.lock composer.lock deno.lock flake.lock gemfile.lock go.sum gradle.lockfile mix.lock npm-shrinkwrap.json package-lock.json packages.lock.json pipfile.lock pnpm-lock.yaml podfile.lock poetry.lock pubspec.lock uv.lock yarn.lock")
var generatedFilePattern = regexp.MustCompile(`\.generated\.|\.gen\.|\.g\.dart$|\.pb\.go$|_pb2(_grpc)?\.py$|\.pb\.(cc|h)$|\.min\.(js|css)$|\.(js|css)\.map$`)
var mockFilePattern = regexp.MustCompile(`(?i:\.snap$|\.(mocks?|fixtures?|stubs?|fakes?)\.[^.]+$)|^([Mm]ocks?|[Ff]ixtures?|[Ss]tubs?|[Ff]akes?)([-_.A-Z]|$)`)
var testFilePattern = regexp.MustCompile(`(?i:\.(test|spec|e2e|eval|stories)\.[^.]+$|_(test|spec)\.[^.]+$|^test_.+\.py$|^conftest\.py$|^(vitest|jest)\.setup\.[^.]+$)|(Tests?|Spec)\.(java|kt|kts|scala|groovy|cs|php|swift|m)$`)
var docsFilePattern = regexp.MustCompile(`(?i)\.(md|mdx|markdown|rst|adoc|txt)$`)
var configTextPattern = regexp.MustCompile(`(?i)^(requirements.*|constraints.*|CMakeLists|robots|llms)\.txt$`)

func changedFileKind(path string) string {
	parts := strings.Split(strings.ReplaceAll(path, "\\", "/"), "/")
	name := parts[len(parts)-1]
	var generated, mock, test bool
	for _, dir := range parts[:len(parts)-1] {
		switch strings.ToLower(dir) {
		case "__generated__", "_generated", "generated":
			generated = true
		case "__fixtures__", "__mocks__", "__snapshots__", "fakes", "fixture", "fixtures", "mock", "mocks", "stubs", "testdata":
			mock = true
		case "__tests__", "__test__", "cypress", "e2e", "evals", "spec", "specs", "test", "tests":
			test = true
		}
	}
	switch {
	case generated || slices.Contains(generatedFileNames, strings.ToLower(name)) || generatedFilePattern.MatchString(name):
		return "generated"
	case mock || mockFilePattern.MatchString(name):
		return "mocks"
	case test || testFilePattern.MatchString(name):
		return "tests"
	case docsFilePattern.MatchString(name) && !configTextPattern.MatchString(name):
		return "docs"
	default:
		return "code"
	}
}

type changedLineCounts struct {
	Additions float64 `json:"additions"`
	Deletions float64 `json:"deletions"`
}
type pullBreakdown map[string]*changedLineCounts

func (r githubDiscussionRequest) readBreakdown(ctx context.Context, number any) (pullBreakdown, error) {
	stats := pullBreakdown{"code": {}, "tests": {}, "mocks": {}, "generated": {}, "docs": {}}
	truncated, err := r.pullFilePages(ctx, number, "PullRequestFileStats", "getFileStats", func(path string, node object) {
		counts := stats[changedFileKind(path)]
		counts.Additions += node["additions"].(float64)
		counts.Deletions += node["deletions"].(float64)
	})
	if err != nil || truncated {
		return nil, err
	}
	return stats, nil
}

func (stats pullBreakdown) result() (pullBreakdown, error) {
	if stats == nil {
		return nil, nil
	}
	// The RPC checks the totals after the provider result has entered the cache.
	for _, kind := range []string{"code", "tests", "mocks", "generated", "docs"} {
		counts := stats[kind]
		field := ""
		switch {
		case counts.Additions < 0:
			field = "additions"
		case counts.Deletions < 0:
			field = "deletions"
		default:
			continue
		}
		return nil, fmt.Errorf("Failed to encode response for RPC %q: Expected a value greater than or equal to 0\n  at [\"value\"][%q][%q]", "pullRequests.changeBreakdown", kind, field)
	}
	return stats, nil
}

func (s *Server) pullChangeBreakdown(ctx context.Context, input object) (pullBreakdown, error) {
	r, err := s.pullRequestReader(ctx, "changeBreakdown", input)
	if err != nil {
		return nil, err
	}
	key, summary := r.fileCacheKey(input)
	ttl := time.Minute
	if summary["state"] == "merged" {
		ttl = 10 * time.Minute
	}
	stats, err := s.pullRevisions.breakdowns.get(ctx, key, ttl, func() (pullBreakdown, error) { return r.readBreakdown(ctx, input["number"]) })
	if err != nil {
		return nil, err
	}
	return stats.result()
}
