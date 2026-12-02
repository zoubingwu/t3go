package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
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

func (s *Server) pullReviewGuide(ctx context.Context, ref object) (object, error) {
	var reader githubDiscussionRequest
	var err error
	if ref["expectedAccountId"] != nil {
		reader, err = s.cachedPullReader(ctx, "detail", ref)
		if err != nil {
			return nil, err
		}
	}
	project, err := projectFrom(s.exportReaders, str(ref, "projectId"))
	const missingHost = "Could not identify this pull request's host."
	if err != nil || project == nil || project["deletedAt"] != nil {
		return nil, guideOperationError("reviewGuide", missingHost, nil)
	}
	s.enrichProject(project)
	host := str(ref, "host")
	if host == "" {
		host = githubRouteFromIdentity(project, asObject(project["repositoryIdentity"])).host
		if host == "" {
			return nil, guideOperationError("reviewGuide", missingHost, nil)
		}
	}
	key := pullKey(host, str(ref, "repository"), ref["number"].(float64))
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
		return nil, err
	}
	return object{"guide": guide, "run": nil, "currentHeadSha": detail["headSha"]}, nil
}
