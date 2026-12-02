package server

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"t3go/internal/workflows"
)

// One trigger worker owns these maps for the lifetime of the loaded definitions.
type workflowOpenedState struct {
	last     map[string]time.Time
	declined map[string]bool
	watches  map[string]workflowWatchClock
}

type workflowOpenedTrigger struct {
	workflow, id, since string
	trigger             workflows.Trigger
}

func (s *Server) fireWorkflowOpened(ctx context.Context, t workflowOpenedTrigger, at time.Time, seen *workflowOpenedState, defs map[string]workflows.Definition) error {
	if t.since == "" {
		_, err := s.db.ExecContext(ctx, "INSERT INTO workflow_triggers(trigger_id,next_at) VALUES(?,?) ON CONFLICT DO NOTHING", t.id, iso(at))
		return err
	}
	if at.Sub(seen.last[t.id]) < time.Minute {
		return nil
	}
	seen.last[t.id] = at
	query := object{"project": t.trigger.Project, "state": "all", "limit": float64(100)}
	if t.trigger.Query != nil {
		query["query"] = *t.trigger.Query
	}
	issues := t.trigger.Kind == "issues"
	if issues {
		query["sort"] = "created"
		query["labels"] = t.trigger.Labels
	}
	entries, err := s.listWorkflowItems(ctx, issues, query)
	if err != nil {
		return err
	}
	type openedItem struct {
		entry   object
		created int64
	}
	var fresh []openedItem
	since, ok := legacyTime(t.since)
	if !ok {
		since = at.UnixMilli()
	}
	for _, v := range entries {
		entry := asObject(v)
		if stamp, ok := legacyTime(rawString(entry, "createdAt")); ok && stamp >= since {
			fresh = append(fresh, openedItem{entry, stamp})
		}
	}
	slices.SortStableFunc(fresh, func(a, b openedItem) int { return cmp.Compare(a.created, b.created) })
	for _, item := range fresh {
		key := "trigger:" + t.id + ":" + rawString(item.entry, "url")
		if !seen.declined[key] {
			var exists bool
			if err = s.exportReaders.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM workflow_runs WHERE workflow=? AND idempotency_key=?)", t.workflow, key).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				ref := workflowOpenedReference(item.entry)
				_, err = s.startWorkflowID(ctx, object{"workflow": t.workflow, "input": item.entry, "idempotencyKey": key}, defs, workflowStartOptions{triggerReference: ref})
				var invalid *rpcFailure
				if errors.As(err, &invalid) && strings.HasPrefix(invalid.Error(), "The payload does not fit workflow ") {
					seen.declined[key] = true
				} else if err != nil {
					return err
				}
			}
		}
		if _, err = s.db.ExecContext(ctx, "UPDATE workflow_triggers SET next_at=? WHERE trigger_id=?", iso(time.UnixMilli(item.created)), t.id); err != nil {
			return err
		}
	}
	return nil
}

func workflowPullReference(entry object) object {
	key := storedPullKey(entry)
	return object{"kind": "pullRequest", "key": jsJSON([]any{key.host, key.repository, key.number}),
		"address": object{"projectId": entry["projectId"], "host": key.host, "repository": key.repository, "number": key.number},
		"title":   entry["title"], "url": entry["url"], "state": entry["state"]}
}

func workflowOpenedReference(entry object) object {
	if entry["tracker"] == nil {
		return workflowPullReference(entry)
	}
	keys := []any{entry["tracker"], entry["host"], strings.ToLower(rawString(entry, "scope")), entry["key"]}
	return object{"kind": "issue", "key": jsJSON(keys),
		"address": object{"projectId": entry["projectId"], "tracker": entry["tracker"], "host": entry["host"], "scope": entry["scope"], "key": entry["key"]},
		"title":   entry["title"], "url": entry["url"], "state": asObject(entry["state"])["category"]}
}
