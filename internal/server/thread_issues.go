package server

import (
	"context"
	"slices"
	"strings"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

func issueKey(tracker, host, scope, key string) string {
	lower := cases.Lower(language.Und)
	return strings.Join([]string{tracker, lower.String(strings.Trim(host, jsWhitespace)), lower.String(strings.Trim(scope, jsWhitespace)), strings.Trim(key, jsWhitespace)}, "\x00")
}

func threadIssueKey(p object) string {
	return issueKey(rawString(p, "tracker"), rawString(p, "host"), rawString(p, "scope"), rawString(p, "key"))
}

func updateIssueLinks(thread, command object, ts string) {
	key := threadIssueKey(command)
	links := arrayField(thread, "issues")
	index := slices.IndexFunc(links, func(v any) bool { return threadIssueKey(asObject(v)) == key })
	if command["type"] == "thread.issue.unlink" {
		if index >= 0 {
			thread["issues"], thread["updatedAt"] = slices.Delete(links, index, index+1), ts
		}
		return
	}
	if index >= 0 {
		return
	}
	link := object{"host": cases.Lower(language.Und).String(rawString(command, "host")), "linkedAt": ts}
	for _, field := range []string{"tracker", "scope", "key", "projectId", "url", "displayKey", "title", "source"} {
		link[field] = command[field]
	}
	thread["issues"], thread["updatedAt"] = append(links, link), ts
}

func issueQueryFailure(cause object) error {
	return &rpcFailure{object{"_tag": "IssueOperationError", "operation": "linkedThreads", "detail": "Could not load linked threads.", "cause": cause}}
}

type storedLinkDefect string

func (e storedLinkDefect) Error() string { return string(e) }
func (e storedLinkDefect) failure() object {
	return object{"_tag": "Die", "defect": namedCause("TypeError", string(e), nil)}
}

func storedLinkField(expression string, value any) (string, error) {
	if value == nil {
		return "", storedLinkDefect("Cannot read properties of null (reading 'trim')")
	}
	if s, ok := value.(string); ok {
		return s, nil
	}
	return "", storedLinkDefect(expression + ".trim is not a function")
}

func (s *Server) linkedIssueThreads(ctx context.Context, input object) (object, error) {
	rows, err := s.exportReaders.QueryContext(ctx, `SELECT t.thread_id,t.project_id,t.title,t.archived_at,
	(json_extract(t.payload_json,'$.settledAt') IS NOT NULL OR json_extract(t.payload_json,'$.settledOverride') IS 'settled'),
	coalesce(json_extract(link.value,'$.tracker'),'null'),json_extract(link.value,'$.host'),json_extract(link.value,'$.scope'),json_extract(link.value,'$.key')
	FROM orchestration_v2_projection_threads t JOIN json_each(t.payload_json,'$.issues') link
	WHERE t.deleted_at IS NULL AND CASE WHEN json_extract(link.value,'$.key')=? THEN json_extract(t.payload_json,'$.lineage.sideChat') IS NOT 1 ELSE 0 END
	ORDER BY t.updated_at DESC,t.thread_id ASC`, input["key"])
	if err != nil {
		return nil, issueQueryFailure(sqliteFailure(err))
	}
	defer rows.Close()
	key := threadIssueKey(input)
	threads := []any{}
	for rows.Next() {
		var id, project, title, archived, hostValue, scopeValue any
		var tracker, k string
		var settled bool
		if err = rows.Scan(&id, &project, &title, &archived, &settled, &tracker, &hostValue, &scopeValue, &k); err != nil {
			return nil, issueQueryFailure(sqliteFailure(err))
		}
		host, err := storedLinkField("key.host", hostValue)
		if err != nil {
			return nil, err
		}
		scope, err := storedLinkField("key.scope", scopeValue)
		if err != nil {
			return nil, err
		}
		if issueKey(tracker, host, scope, k) != key {
			continue
		}
		v := object{"id": id, "projectId": project, "title": title, "archivedAt": archived, "settled": settled}
		threads = append(threads, v)
	}
	if err = rows.Err(); err != nil {
		return nil, issueQueryFailure(sqliteFailure(err))
	}
	value := object{"threads": threads}
	shape := storageContracts.Roots["IssueLinkedThreadsResult"]
	out, ok := decodeStoredShape(shape, value, "")
	if !ok {
		return nil, issueQueryFailure(namedCause("SchemaError", settingShapeError(shape, value, "").Error(), nil))
	}
	return out.(object), nil
}
