package server

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"math"
	"slices"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"
)

func sortTimelineMessages(messages, items []object) {
	ordinals := map[string]float64{}
	for _, item := range items {
		if item["type"] != "user_message" && item["type"] != "assistant_message" {
			continue
		}
		id := rawString(item, "messageId")
		n := item["ordinal"].(float64)
		if previous, ok := ordinals[id]; !ok || n < previous {
			ordinals[id] = n
		}
	}
	ordinal := func(m object) float64 {
		if n, ok := ordinals[rawString(m, "id")]; ok {
			return n
		}
		return math.MaxFloat64
	}
	if len(messages) < 2 {
		return
	}
	collation := collate.New(language.AmericanEnglish)
	slices.SortStableFunc(messages, func(a, b object) int {
		if n := cmp.Compare(ordinal(a), ordinal(b)); n != 0 {
			return n
		}
		if n := cmp.Compare(rawString(a, "createdAt"), rawString(b, "createdAt")); n != 0 {
			return n
		}
		return collation.CompareString(rawString(a, "id"), rawString(b, "id"))
	})
}

type attemptRoot struct{ run, node string }

func visibleLocalItems(proj object, inherited bool) []object {
	items := proj["turnItems"].([]object)
	held, rolled, cancelled, interrupt := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
	superseded := map[attemptRoot]bool{}
	for _, a := range proj["attempts"].([]object) {
		id := rawString(a, "runId")
		switch a["status"] {
		case "superseded":
			superseded[attemptRoot{id, rawString(a, "rootNodeId")}] = true
		case "cancelled":
			cancelled[id] = true
		}
	}
	for _, r := range proj["runs"].([]object) {
		id, status := rawString(r, "id"), rawString(r, "status")
		if status == "rolled_back" {
			if !inherited {
				rolled[id] = true
			} else if cancelled[id] {
				status = "cancelled"
			}
		}
		held[id] = status == "queued" || (status == "cancelled" && r["startedAt"] == nil)
	}
	for _, item := range items {
		if item["type"] == "run_interrupt_request" {
			interrupt[rawString(item, "runId")] = true
		}
	}
	visible := make([]object, 0, len(items))
	for _, item := range items {
		id, node := rawString(item, "runId"), rawString(item, "nodeId")
		if rolled[id] || (held[id] && item["type"] == "user_message" && item["inputIntent"] == "queued_turn") {
			continue
		}
		if item["type"] == "run_interrupt_result" && id != "" && node != "" && superseded[attemptRoot{id, node}] && !interrupt[id] {
			continue
		}
		visible = append(visible, item)
	}
	return visible
}

func timelineRow(visibility string, thread any, item object) object {
	return object{"visibility": visibility, "sourceThreadId": thread, "sourceItemId": item["id"], "item": item}
}

func forkMembership(tx *sql.Tx, child, source, run any) (string, error) {
	var ids string
	err := tx.QueryRow(`SELECT coalesce(f.fork_run_ids_json,(
 SELECT json_group_array(r.run_id) FROM orchestration_v2_projection_runs r
 WHERE r.thread_id=? AND r.ordinal<=(SELECT ordinal FROM orchestration_v2_projection_runs WHERE run_id=?)
 AND NOT coalesce(r.status='rolled_back' AND julianday(r.completed_at)<julianday(f.created_at),0)
 )) FROM orchestration_v2_projection_threads f WHERE f.thread_id=?`, source, run, child).Scan(&ids)
	return ids, err
}

func inheritedRows(tx *sql.Tx, t, fork, source object) ([]object, error) {
	sourceID := rawString(fork, "threadId")
	membershipJSON, err := forkMembership(tx, t["id"], sourceID, fork["runId"])
	if err != nil {
		return nil, err
	}
	var ids []string
	if err = json.Unmarshal([]byte(membershipJSON), &ids); err != nil {
		return nil, err
	}
	membership := map[string]bool{}
	for _, id := range ids {
		membership[id] = true
	}
	runs := map[string]float64{}
	for _, r := range source["runs"].([]object) {
		if ordinal, ok := r["ordinal"].(float64); ok {
			runs[rawString(r, "id")] = ordinal
		}
	}
	boundary, ok := runs[rawString(fork, "runId")]
	if !ok {
		return nil, nil
	}
	var prefix []object
	for _, row := range source["visibleTurnItems"].([]object) {
		item := row["item"].(object)
		if item["threadId"] != sourceID || item["type"] == "fork" {
			prefix = append(prefix, timelineRow("inherited", row["sourceThreadId"], item))
		}
	}
	for _, item := range visibleLocalItems(source, true) {
		run := rawString(item, "runId")
		ordinal, exists := runs[run]
		historical := item["runId"] == nil && source["thread"].(object)["historyOrigin"] == "v1_import"
		if historical || (exists && membership[run] && ordinal <= boundary) {
			prefix = append(prefix, timelineRow("inherited", sourceID, item))
		}
	}
	return prefix, nil
}

type projectionReader func(*sql.Tx, string, map[string]bool) (object, error)

func projectTimeline(tx *sql.Tx, proj object, seen map[string]bool) error {
	return buildTimeline(tx, proj, seen, readThreadProjection)
}

func buildTimeline(tx *sql.Tx, proj object, seen map[string]bool, read projectionReader) error {
	t := proj["thread"].(object)
	id := rawString(t, "id")
	items := proj["turnItems"].([]object)
	sortTimelineMessages(proj["messages"].([]object), items)
	visible := []object{}
	fork, _ := t["forkedFrom"].(object)
	lineage, _ := t["lineage"].(object)
	sourceID := rawString(fork, "threadId")
	if fork["type"] == "run" && lineage["sideChat"] != true && !seen[sourceID] {
		seen[id] = true
		source, err := read(tx, sourceID, seen)
		delete(seen, id)
		if err != nil {
			return err
		}
		visible, err = inheritedRows(tx, t, fork, source)
		if err != nil {
			return err
		}
		marker := object{"id": "turn-item:fork:" + id, "threadId": id, "runId": nil, "nodeId": nil, "providerTurnId": nil, "nativeItemRef": nil, "parentItemId": nil,
			"ordinal": 0, "status": "completed", "title": "Forked from conversation", "startedAt": nil, "completedAt": t["createdAt"], "updatedAt": t["createdAt"], "type": "fork", "source": fork, "targetThreadId": id}
		visible = append(visible, timelineRow("synthetic", sourceID, marker))
	}
	for _, item := range visibleLocalItems(proj, false) {
		visible = append(visible, timelineRow("local", item["threadId"], item))
	}
	for i, row := range visible {
		row["position"] = i
	}
	proj["visibleTurnItems"] = visible
	return nil
}
