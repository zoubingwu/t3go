package server

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

type threadPullKey struct {
	host, repository string
	number           float64
}

func pullKey(host, repo string, number float64) threadPullKey {
	lower := cases.Lower(language.Und)
	key := canonicalLegacyRepo(lower.String(strings.Trim(host, jsWhitespace)) + "/" + lower.String(strings.Trim(repo, jsWhitespace)))
	h, path, _ := strings.Cut(key, "/")
	return threadPullKey{h, canonicalIdentityPath(path), number}
}

func storedPullKey(link object) threadPullKey {
	n, _ := link["number"].(float64)
	return pullKey(rawString(link, "host"), rawString(link, "repository"), n)
}

func singlePullKey(single object) threadPullKey {
	n, _ := single["number"].(float64)
	h, r := (legacyPull{rawString(single, "repository"), rawString(single, "url"), n}).key()
	return threadPullKey{h, r, n}
}

func (k threadPullKey) normalized() threadPullKey { return pullKey(k.host, k.repository, k.number) }

func (key threadPullKey) link(url string, source any, at string) object {
	return object{"host": key.host, "repository": key.repository, "number": key.number, "url": url, "source": source, "linkedAt": at, "snapshot": nil, "stack": nil}
}

func storedPullLinks(thread object) []any {
	if links, ok := thread["pullRequests"].([]any); ok {
		return links
	}
	if single := asObject(thread["linkedPullRequest"]); single != nil {
		return []any{singlePullKey(single).link(rawString(single, "url"), "manual", "1970-01-01T00:00:00.000Z")}
	}
	return []any{}
}

func pullLinkIndex(links []any, key threadPullKey) int {
	return slices.IndexFunc(links, func(v any) bool { return storedPullKey(asObject(v)) == key })
}

func visiblePullLink(v any) bool { return asObject(v)["source"] != "stack-dismissed" }

func addThreadPullLink(thread, input object, ts string, links []any, index int, key threadPullKey) ([]any, bool) {
	source := input["source"]
	link := key.link(rawString(input, "url"), source, ts)
	if index >= 0 {
		old := asObject(links[index])
		if old["source"] != "stack-dismissed" || source == "stack" || source == "stack-dismissed" {
			return links, false
		}
		link = maps.Clone(old)
		link["source"], link["url"] = source, input["url"]
	}
	if url, ok := input["repositoryWebUrl"]; ok {
		link["repositoryWebUrl"] = url
	}
	updated := make([]any, 0, len(links)+2)
	if branch := asObject(thread["branchPullRequest"]); branch != nil && !slices.ContainsFunc(links, visiblePullLink) {
		b := singlePullKey(branch)
		k := b.normalized()
		keep := source == "manual" || (source == "created" && (b.host != key.host || b.repository != key.repository))
		if keep && k != key && pullLinkIndex(links, k) < 0 {
			updated = append(updated, b.link(rawString(branch, "url"), "manual", ts))
		}
	}
	for _, v := range links {
		if storedPullKey(asObject(v)) != key {
			updated = append(updated, v)
		}
	}
	return append(updated, link), true
}

func removeThreadPullLink(links []any, index int, key threadPullKey) []any {
	link := asObject(links[index])
	inStack := link["source"] == "stack" || link["stack"] != nil || slices.ContainsFunc(links, func(v any) bool {
		l := asObject(v)
		if strings.ToLower(rawString(l, "host")) != key.host || strings.ToLower(rawString(l, "repository")) != key.repository {
			return false
		}
		return slices.ContainsFunc(arrayField(asObject(l["stack"]), "layers"), func(v any) bool { return asObject(v)["number"] == key.number })
	})
	if !inStack {
		return slices.Delete(links, index, index+1)
	}
	link["source"] = "stack-dismissed"
	if watch, ok := link["watch"]; ok {
		link["endedWatch"] = watch
		delete(link, "watch")
	}
	return links
}

const reopenWatchChecks = "thread.pull-request-watch.checks-reopen"

func hasChecksAnswer(thread object) bool {
	return slices.ContainsFunc(storedPullLinks(thread), func(v any) bool {
		_, ok := asObject(asObject(v)["watch"])["checksPending"]
		return ok
	})
}

func threadPullChange(thread, input object, ts string) (string, object, string, error) {
	key := storedPullKey(input)
	links := storedPullLinks(thread)
	index := pullLinkIndex(links, key)
	switch input["type"] {
	case reopenWatchChecks:
		if !hasChecksAnswer(thread) {
			return "", nil, "", nil
		}
		for _, entry := range links {
			delete(asObject(asObject(entry)["watch"]), "checksPending")
		}
		thread["pullRequests"] = links
		return "thread.pull-request-synced", thread, "", nil
	case "thread.pull-request-link.sync":
		if index < 0 {
			return "", nil, "Command produced no domain events.", nil
		}
		link := asObject(links[index])
		link["snapshot"], link["stack"] = input["snapshot"], input["stack"]
		thread["pullRequests"] = links
		return "thread.pull-request-link-updated", link, "", nil
	case "thread.pull-request.link":
		var changed bool
		links, changed = addThreadPullLink(thread, input, ts, links, index, key)
		if !changed {
			return "thread.pull-request-synced", thread, "", nil
		}
	case "thread.pull-request.unlink":
		if index < 0 {
			return "thread.pull-request-synced", thread, "", nil
		}
		links = removeThreadPullLink(links, index, key)
	}
	thread["pullRequests"], thread["updatedAt"] = links, ts
	single := asObject(thread["linkedPullRequest"])
	singleKey := singlePullKey(single).normalized()
	if single == nil || !slices.ContainsFunc(links, func(v any) bool {
		return visiblePullLink(v) && storedPullKey(asObject(v)) == singleKey
	}) {
		thread["linkedPullRequest"] = nil
	}
	return "thread.pull-request-synced", thread, "", nil
}

func pullQueryFailure(cause object) error {
	return &rpcFailure{object{"_tag": "PullRequestOperationError", "operation": "linkedThreads", "detail": "Could not load linked threads.", "cause": cause}}
}

func (s *Server) linkedPullThreads(ctx context.Context, input object) (object, error) {
	host, repository := rawString(input, "host"), rawString(input, "repository")
	if host == "" || !strings.Contains(repository, "/") {
		var root string
		err := s.exportReaders.QueryRowContext(ctx, "SELECT workspace_root FROM projection_projects WHERE project_id=? AND deleted_at IS NULL", input["projectId"]).Scan(&root)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return object{"threads": []any{}}, nil
		}
		if err == nil {
			identity, _ := s.identities.available(root, true)
			if host == "" {
				host, _, _ = strings.Cut(rawString(identity, "canonicalKey"), "/")
			}
		}
	}
	threads := []any{}
	if host == "" {
		return object{"threads": threads}, nil
	}
	n, _ := input["number"].(float64)
	key := pullKey(host, repository, n)
	rows, err := s.exportReaders.QueryContext(ctx, `SELECT t.thread_id,t.project_id,t.title,t.archived_at,
	(json_extract(t.payload_json,'$.settledAt') IS NOT NULL OR json_extract(t.payload_json,'$.settledOverride') IS 'settled'),
	json_extract(link.value,'$.host'),json_extract(link.value,'$.repository')
	FROM orchestration_v2_projection_threads t JOIN json_each(t.payload_json,'$.pullRequests') link
	WHERE json_extract(link.value,'$.number')=? AND json_extract(link.value,'$.source')!='stack-dismissed'
	AND t.deleted_at IS NULL AND json_extract(t.payload_json,'$.lineage.sideChat') IS NOT 1
	ORDER BY t.updated_at DESC,t.thread_id ASC`, n)
	if err != nil {
		return nil, pullQueryFailure(sqliteFailure(err))
	}
	defer rows.Close()
	for rows.Next() {
		var id, project, title, archived, h, repo any
		var settled bool
		if err := rows.Scan(&id, &project, &title, &archived, &settled, &h, &repo); err != nil {
			return nil, pullQueryFailure(sqliteFailure(err))
		}
		path, err := storedLinkField("key.repository", repo)
		if err != nil {
			return nil, err
		}
		host, err := storedLinkField("(authority ?? key.host)", h)
		if err != nil {
			return nil, err
		}
		if pullKey(host, path, n) == key {
			threads = append(threads, object{"id": id, "projectId": project, "title": title, "archivedAt": archived, "settled": settled})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, pullQueryFailure(sqliteFailure(err))
	}
	v := object{"threads": threads}
	shape := storageContracts.Roots["PullRequestLinkedThreadsResult"]
	if out, ok := decodeStoredShape(shape, v, ""); ok {
		return out.(object), nil
	}
	return nil, pullQueryFailure(namedCause("SchemaError", settingShapeError(shape, v, "").Error(), nil))
}
