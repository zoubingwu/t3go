package server

import (
	"database/sql"
	"errors"
	"slices"
)

func (t *turn) pendingProviderThread(ts string) object {
	r, thread := t.run, rawString(t.thread, "id")
	return object{
		"id":     "provider-thread:provider:" + t.driver + ":native-thread:" + launchIDPart("pending:"+rawString(r, "id")),
		"driver": t.driver, "providerInstanceId": r["providerInstanceId"],
		"providerSessionId": newProviderSessionID(t.driver, rawString(r, "providerInstanceId"), thread),
		"appThreadId":       thread, "ownerNodeId": nil, "nativeThreadRef": nil, "nativeConversationHeadRef": nil,
		"status": "not_loaded", "firstRunOrdinal": r["ordinal"], "lastRunOrdinal": r["ordinal"],
		"handoffIds": []any{}, "forkedFrom": nil, "createdAt": ts, "updatedAt": ts,
	}
}

func (t *turn) selectTurnProvider(tx *sql.Tx, settings object, ts string) (object, *providerHandoff, error) {
	active := rawString(t.thread, "activeProviderThreadId")
	if active == "" {
		return t.pendingProviderThread(ts), nil, nil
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
	targets, err := objects(tx, `SELECT payload_json FROM orchestration_v2_projection_provider_threads WHERE thread_id=? AND provider_instance_id=? AND owner_node_id IS NULL AND (?=0 OR first_run_ordinal>=?) ORDER BY last_run_ordinal DESC,updated_at DESC LIMIT 1`, thread, targetID, boundary, boundary)
	if err != nil {
		return nil, nil, err
	}
	var provider object
	if len(targets) > 0 {
		provider = targets[0]
	} else {
		provider = t.pendingProviderThread(ts)
	}
	h, err := t.switchHistory(tx, provider, boundary, ts)
	return provider, h, err
}

func (t *turn) switchHistory(tx *sql.Tx, provider object, boundary int, ts string) (*providerHandoff, error) {
	thread := rawString(t.thread, "id")
	runs, err := objects(tx, `SELECT r.payload_json FROM orchestration_v2_projection_runs r WHERE r.thread_id=? AND r.ordinal>=?
 AND (r.status IN ('completed','failed','interrupted') OR r.status='cancelled' AND json_extract(r.payload_json,'$.startedAt') IS NOT NULL)
 ORDER BY r.ordinal`, thread, boundary)
	if err != nil || len(runs) == 0 {
		return nil, err
	}
	var base object
	if provider["nativeThreadRef"] != nil {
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
	h := composeProviderHandoff(thread, t.run, t.selection, latest, provider, nil, t.messageOrigin, items, runs, firstOrdinal, lastOrdinal, ts, false)
	h.record["fromProviderThreadIds"], h.item["fromProviderThreadIds"] = providers, providers
	h.transfer["sourcePoint"], err = transferSourcePoint(tx, latest, nil)
	if err != nil {
		return nil, err
	}
	if provider["nativeThreadRef"] != nil {
		h.record["strategy"], h.item["strategy"] = "delta_since_target_last_seen", "delta_since_target_last_seen"
		asObject(h.transfer["resolution"])["strategy"] = "delta_context"
	}
	if base != nil {
		h.transfer["basePoint"], err = transferSourcePoint(tx, base, nil)
	}
	return h, err
}
