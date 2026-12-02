package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
)

func guideOperationError(operation, detail string, cause object) error {
	v := object{"_tag": "PullRequestOperationError", "operation": operation, "detail": detail}
	if cause != nil {
		v["cause"] = cause
	}
	return &rpcFailure{v}
}

func (s *Server) storedPullGuide(ctx context.Context, key threadPullKey) (object, error) {
	var raw string
	err := s.exportReaders.QueryRowContext(ctx, "SELECT guide_json FROM pull_request_review_guides WHERE host=? AND repository=? AND number=?", key.host, key.repository, key.number).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	const failure = "Could not read the stored review guide."
	if err != nil {
		return nil, guideOperationError("reviewGuide", failure, namedCause("PersistenceSqlError", "SQL error in getPullRequestReviewGuide", sqliteReadFailure(err)))
	}
	if guide := asObject(decodeStoredJSON("PullRequestReviewGuide", []byte(raw))); guide != nil {
		return guide, nil
	}
	return nil, guideOperationError("reviewGuide", failure, guideDecodeCause(raw))
}

func guideDecodeCause(raw string) object {
	var value any
	path := `["guide"]`
	message, issue := "Expected a valid JSON string", "Encoding(InvalidValue)"
	if json.Unmarshal([]byte(raw), &value) == nil {
		shape := storageContracts.Roots["PullRequestReviewGuide"]
		message, path, _ = strings.Cut(settingShapeError(shape, value, path).Error(), "\n  at ")
		issue = "InvalidType"
		switch {
		case message == "Missing key":
			issue = "MissingKey"
		case message == "Expected a non-blank string" || strings.HasPrefix(message, "Expected a value ") || message == "Expected an integer":
			issue = "Composite(Filter(InvalidValue))"
		case message == "Expected object" && strings.HasSuffix(path, `["modelSelection"]`):
			issue = "Encoding(InvalidType)"
		case message == "Expected string" && guideFieldTrimmed(shape, path):
			issue = "Encoding(InvalidType)"
		}
	}
	for range strings.Count(path, "[") {
		issue = "Composite(Pointer(" + issue + "))"
	}
	return namedCause("PersistenceDecodeError", "Decode error in PullRequestReviewGuide: "+issue, namedCause("SchemaError", message+"\n  at "+path, nil))
}

func guideFieldTrimmed(shape int, path string) bool {
	for _, part := range strings.Split(strings.TrimPrefix(path, `["guide"]`), "[") {
		if part == "" {
			continue
		}
		node := storageContracts.Nodes[shape]
		if node.Type == "Arrays" {
			shape = node.Item
			continue
		}
		key := strings.Trim(part, `"]`)
		child, ok := node.Fields[key]
		if !ok {
			return false
		}
		shape = child
	}
	return storageContracts.Nodes[shape].Trim
}

type guideRun struct{ state object }
type reviewGuideRuns struct {
	claim sync.Mutex
	mu    sync.Mutex
	byKey map[threadPullKey]*guideRun
	next  uint64
}

func (s *Server) reviewGuideRequest(ctx context.Context, ref object, generate bool) (object, bool, error) {
	var reader githubDiscussionRequest
	var err error
	if ref["expectedAccountId"] != nil {
		reader, err = s.cachedPullReader(ctx, "detail", ref)
		if err != nil {
			return nil, false, err
		}
	}
	if generate {
		settings, err := s.settings()
		if err != nil {
			return nil, false, guideOperationError("generateReviewGuide", "Could not read the server settings.", nil)
		}
		if settings["reviewGuidesEnabled"] != true {
			return nil, false, guideOperationError("generateReviewGuide", "Review guides are off. Turn them on in Settings → Source control & issues.", nil)
		}
	}
	project, err := projectFrom(s.exportReaders, str(ref, "projectId"))
	const missingHost = "Could not identify this pull request's host."
	if err != nil || project == nil || project["deletedAt"] != nil {
		return nil, false, guideOperationError("reviewGuide", missingHost, nil)
	}
	s.enrichProject(project)
	host := str(ref, "host")
	if host == "" {
		host = githubRouteFromIdentity(project, asObject(project["repositoryIdentity"])).host
		if host == "" {
			return nil, false, guideOperationError("reviewGuide", missingHost, nil)
		}
	}
	key := pullKey(host, str(ref, "repository"), ref["number"].(float64))
	var locator object
	if generate {
		locator = guideLocator(project, key.host, key.repository)
		if locator == nil {
			return nil, false, guideOperationError("generateReviewGuide", "Guides are written from this project's checkout, and this pull request is in another repository. Write it from a project that is a checkout of that repository.", nil)
		}
		s.invalidatePulls(ctx, object{"reference": ref})
	}
	var guide, detail object
	err = reviewParallel(ctx, func(ctx context.Context) error {
		var err error
		guide, err = s.storedPullGuide(ctx, key)
		return err
	}, func(ctx context.Context) error {
		var err error
		if reader.server == nil {
			reader, err = s.cachedPullReader(ctx, "detail", ref)
			if err != nil {
				return err
			}
		}
		detail, err = reader.detail(ctx, ref)
		return err
	})
	if err != nil {
		return nil, false, err
	}
	head := str(detail, "headSha")
	result := object{"guide": guide, "currentHeadSha": detail["headSha"], "run": nil}
	runs := &s.guideRuns
	if !generate {
		runs.mu.Lock()
		if existing := runs.byKey[key]; existing != nil {
			result["run"] = existing.state
		}
		runs.mu.Unlock()
		return result, false, nil
	}
	runs.claim.Lock()
	defer runs.claim.Unlock()
	if head == "" {
		return nil, false, guideOperationError("generateReviewGuide", "This host did not report the pull request's head commit.", nil)
	}
	latest, err := reader.detail(ctx, ref)
	if err != nil {
		return nil, false, err
	}
	if latest["headSha"] != head {
		return nil, false, guideOperationError("generateReviewGuide", "The pull request changed while the guide was starting. Try again.", nil)
	}
	runs.mu.Lock()
	defer runs.mu.Unlock()
	if existing := runs.byKey[key]; existing != nil && existing.state["_tag"] == "Running" && existing.state["headSha"] == head {
		result["run"] = existing.state
		return result, false, nil
	}
	run := &guideRun{object{"_tag": "Running", "startedAt": now(), "headSha": head}}
	if runs.byKey == nil {
		runs.byKey = make(map[threadPullKey]*guideRun)
	}
	runs.byKey[key] = run
	id := fmt.Sprint(runs.next)
	runs.next++
	result["run"] = run.state
	s.jobs.Go(func() {
		written, err := s.writePullGuide(s.ctx, ref, project, locator, detail, id)
		runs.claim.Lock()
		defer runs.claim.Unlock()
		runs.mu.Lock()
		defer runs.mu.Unlock()
		if runs.byKey[key] != run {
			return
		}
		if err == nil && s.ctx.Err() == nil {
			err = s.savePullGuide(s.ctx, key, written)
		}
		if err == nil || s.ctx.Err() != nil {
			delete(runs.byKey, key)
			return
		}
		run.state = object{"_tag": "Failed", "headSha": head, "failedAt": now(), "detail": guideFailureDetail(err)}
	})
	return result, true, nil
}

func (s *Server) savePullGuide(ctx context.Context, key threadPullKey, guide object) error {
	raw := jsonValue(guide)
	if decodeStoredJSON("PullRequestReviewGuide", []byte(raw)) != nil {
		_, err := s.db.ExecContext(ctx, `INSERT INTO pull_request_review_guides(host,repository,number,guide_json) VALUES(?,?,?,?) ON CONFLICT(host,repository,number) DO UPDATE SET guide_json=excluded.guide_json`, key.host, key.repository, key.number, raw)
		if err == nil {
			return nil
		}
	}
	return errors.New("The review guide could not be written.")
}
