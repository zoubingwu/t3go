package server

import (
	"database/sql"
	"errors"
	"slices"
)

func (t *turn) pendingProviderThread(native, ts string) object {
	r, thread := t.run, rawString(t.thread, "id")
	return object{
		"id":     "provider-thread:provider:" + t.driver + ":native-thread:" + launchIDPart(native),
		"driver": t.driver, "providerInstanceId": r["providerInstanceId"],
		"providerSessionId": newProviderSessionID(t.driver, rawString(r, "providerInstanceId"), thread),
		"appThreadId":       thread, "ownerNodeId": nil, "nativeThreadRef": nil, "nativeConversationHeadRef": nil,
		"status": "not_loaded", "firstRunOrdinal": nil, "lastRunOrdinal": nil,
		"handoffIds": []any{}, "forkedFrom": nil, "createdAt": ts, "updatedAt": ts,
	}
}

func (t *turn) selectTurnProvider(tx *sql.Tx, settings object, ts string, merging bool) (object, *providerHandoff, error) {
	active := rawString(t.thread, "activeProviderThreadId")
	if active == "" {
		return t.pendingProviderThread("pending:"+rawString(t.run, "id"), ts), nil, nil
	}
	thread := rawString(t.thread, "id")
	rows, err := objects(tx, "SELECT payload_json FROM orchestration_v2_projection_provider_threads WHERE thread_id=? AND provider_thread_id=?", thread, active)
	if err != nil {
		return nil, nil, err
	}
	if len(rows) == 0 {
		return nil, nil, errors.New("provider thread cannot be resumed")
	}
	previous := rows[0]
	targetID := rawString(t.run, "providerInstanceId")
	if previous["providerInstanceId"] == targetID {
		if previous["driver"] != t.driver {
			return nil, nil, errors.New("provider thread cannot be resumed")
		}
		return previous, nil, nil
	}
	from, to := configuredProvider(settings, rawString(previous, "providerInstanceId")), configuredProvider(settings, targetID)
	if previous["nativeThreadRef"] != nil && from.driver == to.driver && from.key == to.key {
		previous["providerInstanceId"], previous["providerSessionId"] = targetID, newProviderSessionID(to.driver, targetID, thread)
		return previous, nil, nil
	}
	boundary, err := handoffBoundary(tx, thread)
	if err != nil {
		return nil, nil, err
	}
	provider, err := t.latestProviderOrPending(tx, boundary, "pending:"+rawString(t.run, "id"), ts)
	if err != nil {
		return nil, nil, err
	}
	h, err := t.switchHistory(tx, provider, boundary, ts, merging)
	return provider, h, err
}

func (t *turn) latestProviderOrPending(tx *sql.Tx, boundary int, native, ts string) (object, error) {
	targets, err := objects(tx, `SELECT payload_json FROM orchestration_v2_projection_provider_threads WHERE thread_id=? AND provider_instance_id=? AND owner_node_id IS NULL AND (first_run_ordinal IS NULL OR first_run_ordinal>=?) ORDER BY last_run_ordinal DESC,updated_at DESC,provider_thread_id LIMIT 1`, t.thread["id"], t.selection["instanceId"], boundary)
	if err != nil {
		return nil, err
	}
	if len(targets) > 0 {
		return targets[0], nil
	}
	return t.pendingProviderThread(native, ts), nil
}

func (t *turn) switchHistory(tx *sql.Tx, provider object, boundary int, ts string, full bool) (*providerHandoff, error) {
	thread := rawString(t.thread, "id")
	runs, err := objects(tx, `SELECT r.payload_json FROM orchestration_v2_projection_runs r WHERE r.thread_id=? AND r.ordinal>=?
 AND (r.status IN ('completed','failed','interrupted') OR r.status='cancelled' AND json_extract(r.payload_json,'$.startedAt') IS NOT NULL)
 ORDER BY r.ordinal`, thread, boundary)
	if err != nil || len(runs) == 0 {
		return nil, err
	}
	if runs[len(runs)-1]["providerInstanceId"] == t.selection["instanceId"] {
		return nil, nil
	}
	var base object
	delta := provider["nativeThreadRef"] != nil && !full
	if delta {
		for i, r := range slices.Backward(runs) {
			if r["providerThreadId"] != provider["id"] {
				continue
			}
			if r["status"] != "completed" {
				var delivered bool
				err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_provider_turns WHERE run_attempt_id=? AND json_extract(payload_json,'$.promptDropped') IS NOT 1)", r["activeAttemptId"]).Scan(&delivered)
				if err != nil {
					return nil, err
				}
				if !delivered {
					continue
				}
			}
			base = r
			runs = runs[i+1:]
			break
		}
	}
	if len(runs) == 0 {
		return nil, nil
	}
	ids := make([]string, 0, len(runs))
	providers := []any{}
	for _, r := range runs {
		ids = append(ids, rawString(r, "id"))
		if id := r["providerThreadId"]; id != nil && !slices.Contains(providers, id) {
			providers = append(providers, id)
		}
	}
	items, err := storedObjects(tx, "OrchestrationV2TurnItemJson", `SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND run_id IN (SELECT value FROM json_each(?)) ORDER BY ordinal,turn_item_id`, thread, jsonValue(ids))
	if err != nil {
		return nil, err
	}
	latest := runs[len(runs)-1]
	firstOrdinal, lastOrdinal := int(queueNumber(runs[0], "ordinal")), int(queueNumber(latest, "ordinal"))
	h := composeProviderHandoff(thread, t.run, t.selection, latest, provider, nil, t.messageOrigin, items, runs, firstOrdinal, lastOrdinal, ts, false, nil)
	h.record["fromProviderThreadIds"], h.item["fromProviderThreadIds"] = providers, providers
	h.transfer["sourcePoint"], err = transferSourcePoint(tx, latest, nil)
	if err != nil {
		return nil, err
	}
	if delta {
		h.record["strategy"], h.item["strategy"] = "delta_since_target_last_seen", "delta_since_target_last_seen"
		asObject(h.transfer["resolution"])["strategy"] = "delta_context"
	}
	if base != nil {
		h.transfer["basePoint"], err = transferSourcePoint(tx, base, nil)
	}
	return h, err
}

var errHoldProviderSwitch = errors.New("background work is still using the native session")

// Resolve the reserved provider when a queued message actually starts. Only then
// is the preceding run's final answer available for delivery to the new model.
func (t *turn) queuedTurnProvider(tx *sql.Tx, reserved, settings, msg object, ts string) (object, *providerHandoff, []threadChange, error) {
	target := rawString(t.selection, "instanceId")
	native := "pending:" + rawString(t.run, "id")
	if t.run["freshContext"] == true {
		if reserved["providerInstanceId"] != target || reserved["firstRunOrdinal"] != nil || reserved["nativeThreadRef"] != nil {
			reserved = t.pendingProviderThread(native+":fresh", ts)
		}
		return reserved, nil, nil, nil
	}
	activeID := rawString(t.thread, "activeProviderThreadId")
	var active object
	if activeID != "" {
		rows, err := objects(tx, "SELECT payload_json FROM orchestration_v2_projection_provider_threads WHERE thread_id=? AND provider_thread_id=?", t.thread["id"], activeID)
		if err != nil {
			return nil, nil, nil, err
		}
		if len(rows) > 0 {
			active = rows[0]
		}
	}
	boundary, err := handoffBoundary(tx, rawString(t.thread, "id"))
	if err != nil {
		return nil, nil, nil, err
	}
	predates := func(p object) bool {
		return p["firstRunOrdinal"] != nil && int(queueNumber(p, "firstRunOrdinal")) < boundary
	}
	if followsThreadModel(msg) || reserved["providerInstanceId"] != target || predates(reserved) {
		if active["providerInstanceId"] == target && !predates(active) {
			reserved = active
		} else {
			if reserved["providerInstanceId"] != target {
				native += ":" + target
			}
			reserved, err = t.latestProviderOrPending(tx, boundary, native, ts)
			if err != nil {
				return nil, nil, nil, err
			}
		}
	}
	var detach []threadChange
	if active != nil && active["providerInstanceId"] != target {
		sessions, err := storedObjects(tx, "OrchestrationV2ProviderSessionJson", boundSessionsSQL, t.thread["id"])
		if err != nil {
			return nil, nil, nil, err
		}
		from, to := configuredProvider(settings, rawString(active, "providerInstanceId")), configuredProvider(settings, target)
		resume := from.driver == to.driver && from.key == to.key && active["nativeThreadRef"] != nil
		for _, session := range sessions {
			if !liveSession(session) || session["providerInstanceId"] == target {
				continue
			}
			change := detachSession(session, "Provider or model selection changed.", ts)
			if t.s.detachingBackgroundWork(rawString(t.thread, "id"), []threadChange{change}) {
				if resume {
					return nil, nil, nil, errHoldProviderSwitch
				}
				continue
			}
			detach = append(detach, change)
		}
		if resume {
			for _, key := range []string{"status", "nativeThreadRef", "nativeConversationHeadRef", "nativeMetadata"} {
				if value, ok := active[key]; ok {
					reserved[key] = value
				}
			}
			return reserved, nil, detach, nil
		}
	}
	h, err := t.switchHistory(tx, reserved, boundary, ts, false)
	return reserved, h, detach, err
}
