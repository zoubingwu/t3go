package server

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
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
	if _, ok := r.server.github.quota.providerLease(r.providerKey(), false); !ok {
		return nil, githubPROperationError(r.operation, "getFileStats", pausedGitHub(r.route.host))
	}
	ref := r.variables(number)
	stats := pullBreakdown{"code": {}, "tests": {}, "mocks": {}, "generated": {}, "docs": {}}
	for range 5 {
		page, err := r.graph(ctx, "PullRequestFileStats", ref)
		if err != nil {
			return nil, err
		}
		files := asObject(asObject(asObject(page["repository"])["pullRequest"])["files"])
		for _, item := range arrayField(files, "nodes") {
			node := asObject(item)
			if path := rawString(node, "path"); path != "" {
				counts := stats[changedFileKind(path)]
				counts.Additions += node["additions"].(float64)
				counts.Deletions += node["deletions"].(float64)
			}
		}
		next := pageCursor(files)
		if next == "" {
			return stats, nil
		}
		if next == ref["after"] {
			break
		}
		ref["after"] = next
	}
	return nil, nil
}

type pullBreakdownRead struct {
	done     chan struct{}
	value    pullBreakdown
	expires  time.Time
	err      error
	canceled bool
}

func (read *pullBreakdownRead) result() (pullBreakdown, error) {
	if read.err != nil || read.value == nil {
		return read.value, read.err
	}
	// The RPC checks the totals after the provider result has entered the cache.
	for _, kind := range []string{"code", "tests", "mocks", "generated", "docs"} {
		counts := read.value[kind]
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
	return read.value, nil
}

type pullBreakdownCache struct {
	mu      sync.Mutex
	entries pullCacheWindow[pullSummaryKey, *pullBreakdownRead]
}

func (s *Server) pullChangeBreakdown(ctx context.Context, input object) (pullBreakdown, error) {
	r, err := s.pullRequestReader(ctx, "changeBreakdown", input)
	if err != nil {
		return nil, err
	}
	scope := pullRefScope(r.route, input["number"])
	key, summary := s.pullRevisions.summaries.lookup(scope, str(r.route.project, "id"), str(input, "expectedAccountId"), r.providerKey())
	cache := &s.pullRevisions.breakdowns
	for {
		cache.mu.Lock()
		read := cache.entries.values[key]
		if read != nil && (read.expires.IsZero() || time.Now().Before(read.expires)) {
			cache.entries.put(key, read, 128, true)
			cache.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-read.done:
				if read.canceled && ctx.Err() == nil {
					continue
				}
				return read.result()
			}
		}
		read = &pullBreakdownRead{done: make(chan struct{})}
		cache.entries.put(key, read, 128, true)
		cache.mu.Unlock()
		read.value, read.err = r.readBreakdown(ctx, input["number"])
		cache.mu.Lock()
		read.canceled = ctx.Err() != nil
		read.expires = time.Now()
		if read.err == nil {
			ttl := time.Minute
			if summary["state"] == "merged" {
				ttl = 10 * time.Minute
			}
			read.expires = read.expires.Add(ttl)
		}
		close(read.done)
		cache.mu.Unlock()
		return read.result()
	}
}
