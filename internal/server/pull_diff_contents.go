package server

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

type pullDiffPaths struct {
	files map[[2]string]bool
	next  string
}

func (c *pullDiffCache) recordPaths(key pullDiffKey, slice object, observed time.Time) pullDiffPaths {
	page := pullDiffPaths{files: make(map[[2]string]bool), next: str(slice, "nextCursor")}
	for section := range patchSections(rawString(slice, "patch")) {
		old, head := patchFileSides(section)
		if old == "" && head == "" {
			continue
		}
		if old == "" {
			old = head
		}
		if head == "" {
			head = old
		}
		// Keep the path index independent of the patch cache's byte budget.
		page.files[[2]string{strings.Clone(old), strings.Clone(head)}] = true
	}
	key.updated = ""
	c.paths.store(key, page, 128, time.Until(observed.Add(time.Minute)), false)
	return page
}

func (r githubDiscussionRequest) changesFile(ctx context.Context, input object, key pullDiffKey) (bool, error) {
	cache := &r.server.pullRevisions.diffs
	wanted := [2]string{rawString(input, "oldPath"), rawString(input, "newPath")}
	for {
		pathKey := key
		pathKey.updated = ""
		page, ok := cache.paths.peek(pathKey)
		if !ok {
			snapshot, err := cache.read(ctx, key, func(ctx context.Context) (object, error) { return r.diffSlice(ctx, input["number"], key) })
			if err != nil {
				return false, err
			}
			page, ok = cache.paths.peek(pathKey)
			if !ok {
				page = cache.recordPaths(key, snapshot.value, snapshot.at)
			}
		}
		if page.files[wanted] {
			return true, nil
		}
		if page.next == "" {
			return false, nil
		}
		key.cursor = page.next
	}
}

func (s *Server) pullDiffFileContents(ctx context.Context, input object) (object, error) {
	r, err := s.cachedPullReader(ctx, "diffFileContents", input)
	if err != nil {
		return nil, err
	}
	key, err := r.diffKey(ctx, input)
	if err != nil {
		return nil, err
	}
	changed, err := r.changesFile(ctx, input, key)
	if err != nil {
		return nil, err
	}
	if !changed {
		return nil, &rpcFailure{object{"_tag": "PullRequestOperationError", "operation": r.operation, "reason": "not-found", "detail": "This file is not part of the change request."}}
	}
	if _, ok := s.github.quota.providerLease(r.providerKey(), false); !ok {
		return nil, r.contentsError(pausedGitHub(r.route.host))
	}
	base := githubRepoPath(r.repositoryVariables())
	kind := str(input, "changeType")
	old, head, f := r.fileRevisions(ctx, base, int64(input["number"].(float64)), key.commit, kind)
	if f != nil {
		return nil, r.contentsError(f)
	}
	var before, after string
	readSide := func(path, revision string, dest *string) func(context.Context) error {
		return func(ctx context.Context) error {
			body, f := r.diffFileText(ctx, base, path, revision)
			if f != nil {
				return r.contentsError(f)
			}
			*dest = body
			return nil
		}
	}
	readOld := readSide(rawString(input, "oldPath"), old, &before)
	readNew := readSide(rawString(input, "newPath"), head, &after)
	switch kind {
	case "new":
		err = readNew(ctx)
	case "deleted":
		err = readOld(ctx)
	default:
		err = reviewParallel(ctx, readOld, readNew)
	}
	if err != nil {
		return nil, err
	}
	return object{"oldContents": before, "newContents": after}, nil
}

func (r githubDiscussionRequest) contentsError(f *githubFailure) error {
	return githubPROperationError(r.operation, "getDiffFileContents", f)
}

func (r githubDiscussionRequest) diffFileText(ctx context.Context, base, path, revision string) (string, *githubFailure) {
	segments := strings.Split(path, "/")
	for i, s := range segments {
		segments[i] = githubURIComponent(s)
	}
	target := base + "/contents/" + strings.Join(segments, "/") + "?ref=" + githubURIComponent(revision)
	text, over, f := r.diffBytes(ctx, target, "application/vnd.github.raw+json", 1<<20)
	if f != nil {
		return "", f
	}
	if over || strings.ContainsRune(text, 0) || !utf8.ValidString(text) {
		detail := "The diff file '" + path + "' is binary."
		if over {
			detail = "The diff file '" + path + "' exceeds the 1 MB expansion limit."
		}
		return "", githubError("GitHubDiffFileContentsUnavailableError", detail)
	}
	return text, nil
}

func (r githubDiscussionRequest) fileRevisions(ctx context.Context, repo string, number int64, commit, kind string) (string, string, *githubFailure) {
	path := repo + "/pulls/" + strconv.FormatInt(number, 10)
	if commit != "" {
		if !diffCommitSHA.MatchString(commit) {
			return "", "", githubError("GitHubDiffCommitError", "The named commit was not a commit sha.")
		}
		path = repo + "/commits/" + commit
	}
	raw, _, f := r.diffBytes(ctx, path, "application/vnd.github+json", 8<<20)
	if f != nil {
		return "", "", f
	}
	var refs object
	var base, head string
	if json.Unmarshal([]byte(raw), &refs) == nil {
		if decoded, ok := decodeStoredShape(storageContracts.Roots["GitHubDiffRevisions"], refs, ""); ok {
			row := asObject(decoded)
			if commit == "" {
				base, head = rawString(asObject(row["base"]), "sha"), rawString(asObject(row["head"]), "sha")
			} else {
				head = rawString(row, "sha")
				if parents := arrayField(row, "parents"); len(parents) > 0 {
					base = rawString(asObject(parents[0]), "sha")
				}
			}
		}
	}
	rootNew := commit != "" && kind == "new" && base == ""
	if !diffCommitSHA.MatchString(head) || (!rootNew && !diffCommitSHA.MatchString(base)) {
		detail := fmt.Sprintf("Pull request #%d reported no usable base and head revisions.", number)
		if commit != "" {
			detail = "Commit " + commit + " reported no usable revisions for this file."
		}
		return "", "", githubError("GitHubDiffRevisionsUnavailableError", detail)
	}
	if commit == "" && kind != "new" {
		path := repo + "/compare/" + base + "..." + head + "?per_page=1&page=2"
		raw, _, f := r.diffBytes(ctx, path, "application/vnd.github+json", 8<<20)
		var comparison object
		if f == nil && json.Unmarshal([]byte(raw), &comparison) == nil {
			if mergeBase := rawString(asObject(comparison["merge_base_commit"]), "sha"); diffCommitSHA.MatchString(mergeBase) {
				base = mergeBase
			}
		}
	}
	return base, head, nil
}
