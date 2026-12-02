package server

import (
	"cmp"
	"database/sql"
	"fmt"
	"maps"
	"slices"

	"github.com/google/uuid"
)

type providerHandoff struct{ provider, record, transfer, item object }

func handoffBoundary(tx *sql.Tx, thread string) (int, error) {
	return handoffBoundaryIn(tx, thread, nil)
}
func handoffBoundaryIn(tx *sql.Tx, thread string, membership any) (int, error) {
	var boundary int
	err := tx.QueryRow(`SELECT coalesce(max(r.ordinal),0) FROM orchestration_v2_projection_runs r WHERE r.thread_id=?1 AND (?2 IS NULL OR r.run_id IN (SELECT value FROM json_each(?2))) AND json_extract(r.payload_json,'$.freshContext')=1 AND r.status!='queued'
 AND NOT (r.status='cancelled' AND json_extract(r.payload_json,'$.startedAt') IS NULL AND json_extract(r.payload_json,'$.restartContinuationOfRunId') IS NULL)
 AND coalesce((SELECT json_type(i.payload_json,'$.scheduledTaskId') IS NOT NULL FROM orchestration_v2_projection_turn_items i WHERE i.thread_id=r.thread_id AND i.type='user_message' AND i.run_id=r.run_id ORDER BY i.ordinal LIMIT 1),
 (SELECT json_type(i.payload_json,'$.scheduledTaskId') IS NOT NULL FROM orchestration_v2_projection_turn_items i WHERE i.thread_id=r.thread_id AND i.type='user_message' AND json_extract(i.payload_json,'$.messageId')=json_extract(r.payload_json,'$.userMessageId') ORDER BY i.ordinal LIMIT 1),0)=0`, thread, membership).Scan(&boundary)
	return boundary, err
}

func prepareProviderHandoff(tx *sql.Tx, thread string, run, model, previous, turn, msg object, attempt int, ts string) (*providerHandoff, error) {
	boundary, err := handoffBoundary(tx, thread)
	if err != nil {
		return nil, err
	}
	to := rawString(model, "instanceId")
	roots, err := storedObjects(tx, "OrchestrationV2ProviderThreadJson", `SELECT payload_json FROM orchestration_v2_projection_provider_threads WHERE thread_id=? AND provider_instance_id=? AND owner_node_id IS NULL AND provider_thread_id!=? AND (?=0 OR first_run_ordinal>=?) ORDER BY coalesce(last_run_ordinal,0) DESC,updated_at DESC,provider_thread_id LIMIT 1`, thread, to, previous["id"], boundary, boundary)
	if err != nil {
		return nil, err
	}
	var provider object
	if len(roots) > 0 {
		provider = roots[0]
	} else {
		id := "provider-thread:provider:codex:native-thread:" + launchIDPart(fmt.Sprintf("pending:%s:attempt:%d", run["id"], attempt))
		provider = object{
			"id":                        id,
			"driver":                    "codex",
			"providerInstanceId":        to,
			"appThreadId":               thread,
			"ownerNodeId":               nil,
			"nativeThreadRef":           nil,
			"nativeConversationHeadRef": nil,
			"status":                    "not_loaded",
			"firstRunOrdinal":           run["ordinal"],
			"forkedFrom":                nil,
			"createdAt":                 ts,
		}
	}
	if provider["providerSessionId"] == nil {
		provider["providerSessionId"] = codexSessionID(to)
	}
	provider["lastRunOrdinal"], provider["updatedAt"] = run["ordinal"], ts
	return buildProviderHandoff(tx, thread, run, model, previous, provider, turn, msg, boundary, ts, false)
}

func buildProviderHandoff(tx *sql.Tx, thread string, run, model, previous, provider, turn, msg object, boundary int, ts string, recovery bool) (*providerHandoff, error) {
	end := int(queueNumber(run, "ordinal"))
	itemQuery := `SELECT i.payload_json FROM orchestration_v2_projection_turn_items i WHERE i.thread_id=?1 AND (?2=0 OR i.run_id IN (SELECT run_id FROM orchestration_v2_projection_runs WHERE thread_id=?1 AND ordinal>=?2))`
	args := []any{thread, boundary}
	if recovery {
		end = max(max(1, boundary), end-1)
		itemQuery += ` AND (i.run_id IS NULL OR i.run_id IN (SELECT run_id FROM orchestration_v2_projection_runs WHERE thread_id=?1 AND ordinal<?3 AND status!='rolled_back'))`
		args = append(args, run["ordinal"])
	}
	items, err := storedObjects(tx, "OrchestrationV2TurnItemJson", itemQuery+" ORDER BY i.ordinal,i.turn_item_id", args...)
	if err != nil {
		return nil, err
	}
	runs, err := storedObjects(tx, "OrchestrationV2RunJson", taskRunsSQL, thread)
	if err != nil {
		return nil, err
	}
	return composeProviderHandoff(thread, run, model, previous, provider, turn, msg, items, runs, boundary, end, ts, recovery, nil), nil
}

func composeProviderHandoff(thread string, run, model, previous, provider, turn, msg object, items, runs []object, boundary, end int, ts string, recovery bool, branch object) *providerHandoff {
	merge := branch["type"] == "merge_back"
	to := rawString(model, "instanceId")
	statuses := map[any]any{}
	instances := []string{}
	selections := []object{}
	selectionIndex := map[[2]string]int{}
	for _, r := range runs {
		statuses[r["id"]] = r["status"]
		if queueNumber(r, "ordinal") < float64(max(1, boundary)) || queueNumber(r, "ordinal") > float64(end) {
			continue
		}
		id := rawString(r, "providerInstanceId")
		if !slices.Contains(instances, id) {
			instances = append(instances, id)
		}
		m := asObject(r["modelSelection"])
		key := [2]string{rawString(m, "instanceId"), rawString(m, "model")}
		if i, ok := selectionIndex[key]; ok {
			selections[i] = m
		} else {
			selectionIndex[key] = len(selections)
			selections = append(selections, m)
		}
	}
	messages := []object{}
	for _, item := range items {
		if m := historicalItem(item); m != nil {
			if status := statuses[m["runId"]]; status != nil && !merge {
				m["runStatus"] = status
			}
			messages = append(messages, m)
		}
	}
	first, last := "none", "none"
	if len(items) > 0 {
		first, last = rawString(items[0], "id"), rawString(items[len(items)-1], "id")
	}
	sourceThread := cmp.Or(rawString(previous, "appThreadId"), thread)
	coverage := fmt.Sprintf("Provider context handoff. Thread: %s. Covered app runs: %d-%v.\nSource item range: %s through %s.\nRecover an omitted item only when the request needs it, with t3_thread_read({threadId:\"%s\",view:\"activity\",itemId:\"<omitted item ID>\",maxCharsPerItem:4000}); continue long text with textOffset=nextTextOffset until null. Items included below need no read. Run/item IDs identify historical activity; no foreign tool calls are replayed.", sourceThread, max(1, boundary), end, first, last, sourceThread)
	selected := selectHistory(messages, coverage, nil, 0, handoffTokenCap())
	from := rawString(previous, "providerInstanceId")
	part := launchIDPart(thread)
	hid := "context-handoff:thread:" + part + ":from-provider-instance:" + launchIDPart(from) + ":to-provider-instance:" + launchIDPart(to) + ":" + uuid.NewString()
	transferKind := "provider_handoff"
	if recovery {
		transferKind = "provider_resume_fallback"
	} else if !merge {
		provider["handoffIds"] = append(arrayField(provider, "handoffIds"), hid)
	}
	tid := rawString(branch, "id")
	if tid == "" {
		tid = "context-transfer:type:" + transferKind + ":source-thread:" + part + ":target-thread:" + part + ":" + uuid.NewString()
	}
	h := object{
		"id":                          hid,
		"transferId":                  tid,
		"threadId":                    thread,
		"targetRunId":                 run["id"],
		"fromProviderThreadIds":       []any{previous["id"]},
		"toProviderThreadId":          provider["id"],
		"coveredRunOrdinals":          object{"from": max(1, boundary), "to": end},
		"strategy":                    "full_thread_summary",
		"status":                      "ready",
		"summaryMessageId":            nil,
		"summaryText":                 selected.summary(),
		"history":                     object{"messages": selected.messages, "coverage": coverage, "omittedItems": len(selected.omitted), "omittedItemIds": selected.omitted},
		"createdByProviderInstanceId": nil,
		"createdAt":                   ts,
		"updatedAt":                   ts,
	}
	point := object{"threadId": thread, "runId": run["id"]}
	for k, v := range (object{"checkpointId": run["checkpointId"], "providerThreadRef": previous["nativeThreadRef"], "providerTurnRef": turn["nativeTurnRef"]}) {
		if v != nil {
			point[k] = v
		}
	}
	transfer := object{
		"id":                       tid,
		"type":                     "provider_handoff",
		"sourceThreadId":           thread,
		"targetThreadId":           thread,
		"sourcePoint":              point,
		"basePoint":                nil,
		"sourceProviderInstanceId": from,
		"targetProviderInstanceId": to,
		"targetRunId":              run["id"],
		"status":                   "consumed",
		"resolution":               object{"strategy": "portable_context", "contextHandoffId": hid},
		"createdBy":                msg["createdBy"],
		"error":                    nil,
		"createdAt":                ts,
		"updatedAt":                ts,
		"consumedAt":               ts,
	}
	item := object{
		"id":                      "turn-item:run:" + launchIDPart(rawString(run, "id")) + ":signal:" + launchIDPart("context-handoff:"+hid),
		"threadId":                thread,
		"runId":                   run["id"],
		"nodeId":                  run["rootNodeId"],
		"providerThreadId":        provider["id"],
		"providerTurnId":          nil,
		"nativeItemRef":           nil,
		"parentItemId":            nil,
		"status":                  "completed",
		"title":                   "Provider handoff",
		"startedAt":               ts,
		"updatedAt":               ts,
		"completedAt":             ts,
		"type":                    "handoff",
		"contextHandoffId":        hid,
		"fromProviderThreadIds":   h["fromProviderThreadIds"],
		"toProviderThreadId":      provider["id"],
		"fromProviderInstanceIds": instances,
		"toProviderInstanceId":    to,
		"fromModelSelections":     selections,
		"toModel":                 model["model"],
		"strategy":                h["strategy"],
		"summary":                 h["summaryText"],
	}
	if branch != nil {
		transfer = maps.Clone(branch)
		transfer["targetRunId"], transfer["targetProviderInstanceId"] = run["id"], to
		transfer["status"], transfer["resolution"], transfer["error"] = "resolved_portable", object{"strategy": "portable_context", "contextHandoffId": hid}, nil
		transfer["updatedAt"] = ts
		item["title"] = "Fork context"
		if merge {
			summary := mergeDeltaSummary(branch, max(1, boundary), end, items)
			h["summaryText"], h["strategy"] = summary, "fork_delta_summary"
			item["title"], item["summary"], item["strategy"] = "Merge-back context", summary, h["strategy"]
			transfer["status"], transfer["resolution"], transfer["consumedAt"] = "consumed", object{"strategy": "fork_delta_context", "contextHandoffId": hid}, ts
		}
	}
	if recovery {
		transfer["sourcePoint"] = object{"threadId": thread}
		transfer["createdBy"], transfer["status"], transfer["consumedAt"] = "system", "resolved_portable", nil
		item["id"] = "turn-item:run:" + launchIDPart(rawString(run, "id")) + ":signal:resume-fallback-handoff"
		item["title"], item["fromProviderInstanceIds"] = "Recovered context", []string{from}
		models := []object{}
		for _, r := range slices.Backward(runs) {
			if r["providerThreadId"] == provider["id"] && r["startedAt"] != nil && queueNumber(r, "ordinal") < queueNumber(run, "ordinal") {
				models = append(models, asObject(r["modelSelection"]))
				break
			}
		}
		item["fromModelSelections"] = models
	}
	return &providerHandoff{provider, h, transfer, item}
}

func (t *turn) prepareResumeRecovery(tx *sql.Tx, ts string) (object, error) {
	thread := rawString(t.thread, "id")
	boundary, err := handoffBoundary(tx, thread)
	if err != nil {
		return nil, err
	}
	provider := object{"id": t.run["providerThreadId"], "providerInstanceId": t.run["providerInstanceId"]}
	h, err := buildProviderHandoff(tx, thread, t.run, t.selection, provider, provider, nil, nil, boundary, ts, true)
	if err != nil {
		return nil, err
	}
	meta := changeMeta(t.run["id"], nil, t.run["providerInstanceId"], nil)
	for _, change := range []threadChange{{"context-handoff.updated", ts, h.record, meta, nil}, {"context-transfer.updated", ts, h.transfer, meta, nil}} {
		if err = storeSystemThreadChange(tx, thread, change); err != nil {
			return nil, err
		}
	}
	session, _, err := t.readProviderSession(tx, ts)
	if err != nil {
		return nil, err
	}
	return h.item, storeSystemThreadChange(tx, thread, threadChange{"provider-session.updated", ts, session, changeMeta(nil, nil, t.run["providerInstanceId"], "codex"), nil})
}
