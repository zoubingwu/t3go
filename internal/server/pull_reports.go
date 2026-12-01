package server

import (
	"context"
	"maps"
	"net/url"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
)

type reportedPullState struct {
	state string
	draft any // An omitted draft flag and false are distinct reports.
	at    time.Time
}

type pullStateReports struct {
	mu      sync.Mutex
	states  map[string]reportedPullState
	order   []string
	missing map[pullSyncGroup]bool
	pending map[threadPullKey]bool
	wake    chan struct{}
}

func (s *Server) reportPullState(ctx context.Context, input object) error {
	ref := asObject(input["reference"])
	route, err := s.resolvePullRoute(ctx, ref, false)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	number := ref["number"].(float64)
	scope := pullRefScope(route, number)
	q := &s.pullReports
	q.mu.Lock()
	defer q.mu.Unlock()
	next := reportedPullState{str(input, "state"), input["isDraft"], time.Now()}
	if prev, ok := q.states[scope]; ok {
		if next.state == prev.state && next.draft == prev.draft && next.at.Sub(prev.at) < 5*time.Minute {
			return nil
		}
		q.order = slices.DeleteFunc(q.order, func(key string) bool { return key == scope })
	}
	if len(q.order) >= 2048 {
		delete(q.states, q.order[0])
		q.order = q.order[1:]
	}
	if q.states == nil {
		q.states = make(map[string]reportedPullState)
	}
	q.states[scope] = next
	q.order = append(q.order, scope)
	q.requestLocked(pullKey(route.host, route.repository, number))
	return nil
}

func (q *pullStateReports) request(key threadPullKey) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.requestLocked(key)
}

func (s *Server) requestPullRef(ctx context.Context, ref object) {
	if ref == nil {
		return
	}
	host := str(ref, "host")
	if host == "" {
		project, err := projectFrom(s.exportReaders, str(ref, "projectId"))
		if err != nil || project["deletedAt"] != nil {
			return
		}
		host = s.githubProjectRoute(ctx, project).host
	}
	if host != "" {
		s.pullReports.request(pullKey(host, str(ref, "repository"), ref["number"].(float64)))
	}
}

func (s *Server) requestThreadPulls(id string, afterSettlement bool) {
	var raw []byte
	if err := s.exportReaders.QueryRowContext(s.ctx, "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id=? AND deleted_at IS NULL AND archived_at IS NULL", id).Scan(&raw); err != nil {
		return
	}
	thread, _ := decodeStoredJSON("OrchestrationV2AppThreadJson", raw).(object)
	q := &s.pullReports
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, v := range arrayField(thread, "pullRequests") {
		link := asObject(v)
		state := str(asObject(link["snapshot"]), "state")
		if !visiblePullLink(v) {
			continue
		}
		key := storedPullKey(link)
		if afterSettlement {
			if state == "open" || state == "closed" {
				q.requestLocked(key)
			}
		} else if link["snapshot"] == nil && !q.missing[pullSyncGroup{str(thread, "projectId"), key}] {
			q.requestLocked(key)
		}
	}
}

func (q *pullStateReports) requestLocked(key threadPullKey) {
	if q.pending == nil {
		q.pending = make(map[threadPullKey]bool)
	}
	q.pending[key] = true
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

type pullSyncGroup struct {
	project string
	key     threadPullKey
}

type pullSyncEntry struct {
	thread  string
	link    object
	links   []any
	settled bool
}

func (s *Server) linkedPullGroups() (map[pullSyncGroup][]pullSyncEntry, []pullSyncGroup, error) {
	rows, err := s.exportReaders.QueryContext(s.ctx, `SELECT payload_json FROM orchestration_v2_projection_threads
	WHERE deleted_at IS NULL AND json_extract(payload_json,'$.archivedAt') IS NULL AND json_array_length(payload_json,'$.pullRequests') > 0
	ORDER BY updated_at,thread_id`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	groups := map[pullSyncGroup][]pullSyncEntry{}
	var order []pullSyncGroup
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, nil, err
		}
		t, _ := decodeStoredJSON("OrchestrationV2AppThreadJson", raw).(object)
		if t == nil {
			return nil, nil, &projectionSchemaError{"OrchestrationV2AppThreadJson", raw}
		}
		links := arrayField(t, "pullRequests")
		for _, v := range links {
			if !visiblePullLink(v) {
				continue
			}
			link := asObject(v)
			key := pullSyncGroup{str(t, "projectId"), storedPullKey(link)}
			if groups[key] == nil {
				order = append(order, key)
			}
			groups[key] = append(groups[key], pullSyncEntry{str(t, "id"), link, links, t["settledOverride"] == "settled" || t["settledAt"] != nil})
		}
	}
	return groups, order, rows.Err()
}

func (s *Server) applyReportedPull(entry pullSyncEntry, key threadPullKey, fields, stack object, ts string, linked map[threadPullKey]bool) error {
	if !entry.settled {
		for _, v := range arrayField(stack, "layers") {
			n := asObject(v)["number"].(float64)
			sibling := pullKey(key.host, key.repository, n)
			if linked[sibling] || pullLinkIndex(entry.links, sibling) >= 0 {
				continue
			}
			url, ok := siblingGithubURL(str(entry.link, "url"), n)
			if !ok {
				continue
			}
			_, err := s.changeThreadSidebar(object{"type": "thread.pull-request.link", "commandId": "server:pr-stack-link:" + entry.thread + ":" + uuid.NewString(), "threadId": entry.thread, "host": key.host, "repository": entry.link["repository"], "number": n, "url": url, "source": "stack"})
			if err != nil {
				return err
			}
		}
	}
	prev := asObject(entry.link["snapshot"])
	snapshot := knownPullMergeability(prev, fields)
	if samePullSnapshot(prev, snapshot) && reflect.DeepEqual(asObject(entry.link["stack"]), stack) {
		return nil
	}
	snapshot = maps.Clone(snapshot)
	snapshot["syncedAt"] = ts
	var stackValue any
	if stack != nil {
		stackValue = stack
	}
	_, err := s.changeThreadSidebar(object{"type": "thread.pull-request-link.sync", "commandId": "server:pr-sync:" + entry.thread + ":" + uuid.NewString(), "threadId": entry.thread, "host": key.host, "repository": entry.link["repository"], "number": key.number, "snapshot": snapshot, "stack": stackValue})
	return err
}

func pullStackIdentity(stack object) object {
	if stack == nil {
		return nil
	}
	id := maps.Clone(stack)
	layers := []any{}
	for _, v := range arrayField(stack, "layers") {
		row := asObject(v)
		layers = append(layers, object{"number": row["number"], "headBranch": row["headBranch"], "state": row["state"]})
	}
	id["layers"] = layers
	return id
}

func siblingGithubURL(raw string, number float64) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return "", false
	}
	match := githubPullPath.FindStringSubmatch(u.EscapedPath())
	if match == nil {
		return "", false
	}
	return u.Scheme + "://" + u.Host + "/" + match[1] + "/" + match[2] + "/pull/" + jsJSON(number), true
}
