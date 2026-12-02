package server

import (
	"database/sql"
	"errors"
	"maps"
	"slices"
)

type forkHistoryPart struct {
	items, runs []object
	parent      object
	cleared     bool
}

// Each ancestor contributes only the conversation which existed at its fork point.
func forkHistorySegment(tx *sql.Tx, child, point object) (forkHistoryPart, error) {
	var part forkHistoryPart
	thread := rawString(point, "threadId")
	parent, err := threadRow(tx, thread)
	if err != nil {
		return part, err
	}
	membership, err := forkMembership(tx, child["id"], thread, point["runId"])
	if err != nil {
		return part, err
	}
	return localHistorySegment(tx, parent, membership, true)
}

func localHistorySegment(tx *sql.Tx, parent object, membership string, inherited bool) (forkHistoryPart, error) {
	var part forkHistoryPart
	thread := rawString(parent, "id")
	boundary, err := handoffBoundaryIn(tx, thread, membership)
	if err != nil {
		return part, err
	}
	runs, err := objects(tx, `SELECT payload_json FROM orchestration_v2_projection_runs WHERE thread_id=? AND ordinal>=? AND run_id IN (SELECT value FROM json_each(?)) ORDER BY ordinal`, thread, boundary, membership)
	if err != nil {
		return part, err
	}
	ids := make([]string, 0, len(runs))
	for _, run := range runs {
		ids = append(ids, rawString(run, "id"))
	}
	included := jsonValue(ids)
	items, err := storedObjects(tx, "OrchestrationV2TurnItemJson", `SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND (run_id IN (SELECT value FROM json_each(?)) OR (? AND run_id IS NULL)) ORDER BY ordinal,turn_item_id`, thread, included, inherited && boundary == 0 && parent["historyOrigin"] == "v1_import")
	if err != nil {
		return part, err
	}
	attempts, err := objects(tx, `SELECT payload_json FROM orchestration_v2_projection_run_attempts WHERE thread_id=? AND run_id IN (SELECT value FROM json_each(?))`, thread, included)
	if err != nil {
		return part, err
	}
	visible := visibleLocalItems(object{"runs": runs, "attempts": attempts, "turnItems": items}, inherited)
	return forkHistoryPart{visible, runs, parent, boundary > 0}, nil
}

func portableForkHistory(tx *sql.Tx, child, point object) ([]object, []object, error) {
	var segments [][]object
	var sourceRuns []object
	seen := map[string]bool{rawString(child, "id"): true}
	for point["runId"] != nil && !seen[rawString(point, "threadId")] {
		seen[rawString(point, "threadId")] = true
		part, err := forkHistorySegment(tx, child, point)
		if err != nil {
			return nil, nil, err
		}
		if len(segments) == 0 {
			sourceRuns = part.runs
		}
		segments = append(segments, part.items)
		if part.cleared || asObject(part.parent["lineage"])["sideChat"] == true {
			break
		}
		child, point = part.parent, asObject(part.parent["forkedFrom"])
	}
	slices.Reverse(segments)
	return slices.Concat(segments...), sourceRuns, nil
}

func (t *turn) portableForkHandoff(tx *sql.Tx, provider object, ts string) (*providerHandoff, error) {
	if asObject(t.thread["lineage"])["relationshipToParent"] != "fork" || t.run["freshContext"] == true {
		return nil, nil
	}
	transfers, err := objects(tx, "SELECT payload_json FROM orchestration_v2_projection_context_transfers WHERE target_thread_id=? AND type='fork' AND status='pending' LIMIT 1", t.thread["id"])
	if err != nil || len(transfers) == 0 {
		return nil, err
	}
	transfer := transfers[0]
	point := asObject(transfer["sourcePoint"])
	if point["runId"] == nil {
		return nil, nil
	}
	source, err := forkSourceRun(tx, rawString(point, "threadId"), object{"type": "run", "runId": point["runId"]})
	if err != nil {
		return nil, err
	}
	if source == nil {
		return nil, errors.New("fork source run is unavailable")
	}
	ref := asObject(point["providerThreadRef"])
	stable := source["status"] == "completed" || source["status"] == "waiting"
	native := (t.driver == "codex" || t.driver == "claudeAgent") && ref["driver"] == t.driver && ref["strength"] == "strong" && asObject(point["providerTurnRef"])["nativeId"] != nil
	if stable && native && t.run["providerInstanceId"] == source["providerInstanceId"] {
		return nil, nil
	}
	items, runs, err := portableForkHistory(tx, t.thread, point)
	if err != nil {
		return nil, err
	}
	return t.branchHandoff(provider, source, transfer, items, runs, ts), nil
}

func (t *turn) branchHandoff(provider, source, transfer object, items, runs []object, ts string) *providerHandoff {
	ordinals := make(map[any]int, len(runs))
	for _, r := range runs {
		ordinals[r["id"]] = int(queueNumber(r, "ordinal"))
	}
	low, high := 0, 1
	for _, item := range items {
		if n := ordinals[item["runId"]]; n > 0 {
			if low == 0 || n < low {
				low = n
			}
			high = max(high, n)
		}
	}
	origin := object{"id": source["providerThreadId"], "providerInstanceId": source["providerInstanceId"], "appThreadId": transfer["sourceThreadId"]}
	h := composeProviderHandoff(rawString(t.thread, "id"), t.run, t.selection, origin, provider, nil, t.messageOrigin, items, runs, max(low, 1), high, ts, false, transfer)
	h.item["fromModelSelections"] = []any{source["modelSelection"]}
	h.item["fromProviderInstanceIds"] = []any{source["providerInstanceId"]}
	if origin["id"] == nil {
		h.record["fromProviderThreadIds"], h.item["fromProviderThreadIds"] = []any{}, []any{}
	}
	return h
}

func (t *turn) storeForkStage(tx *sql.Tx, cmd string, transfer object) (int64, error) {
	change := threadChange{"context-transfer.updated", rawString(transfer, "updatedAt"), transfer, changeMeta(t.run["id"], nil, t.run["providerInstanceId"], nil), nil}
	c := sidebarCommand{thread: rawString(t.thread, "id"), id: cmd, op: "message.dispatch"}
	return c.applyChangeBatch(tx, []threadChange{change}, change.at, 0)
}

func consumedFork(transfer object, ts string) object {
	done := maps.Clone(transfer)
	done["status"], done["consumedAt"], done["updatedAt"] = "consumed", ts, ts
	return done
}
