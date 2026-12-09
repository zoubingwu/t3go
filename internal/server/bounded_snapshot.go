package server

import (
	"database/sql"
	"maps"
	"reflect"
	"slices"
	"strings"
)

type snapshotOptions struct {
	pruneMessages, deferTurns, deferWork, compactBodies, compactItems, dedupe, compactIDs, legacyProjection bool
	rowLimit                                                                                                int
}

func activeRun(run object) bool {
	switch run["status"] {
	case "queued", "preparing", "starting", "running", "waiting":
		return true
	}
	return false
}
func filterRecords(p object, field string, keep func(object) bool) {
	p[field] = slices.DeleteFunc(p[field].([]object), func(m object) bool { return !keep(m) })
}

func snapshotIndexWindow(rows []object, opts snapshotOptions, latestRun string) []object {
	anchors := []int{}
	seen := map[string]bool{}
	for i, row := range rows {
		m := row["item"].(object)
		run := rawString(m, "runId")
		if !opts.legacyProjection && (turnStart(m) || (m["type"] == "notification" && run != "" && !seen[run])) {
			anchors = append(anchors, i)
		}
		if m["type"] == "user_message" || m["type"] == "notification" {
			seen[run] = true
		}
	}
	start, latest, users := 0, -1, 0
	for j := len(anchors) - 1; j >= 0; j-- {
		i := anchors[j]
		if userTurn(rows[i]) {
			if latest < 0 {
				latest = i
			}
			users++
		}
		if users == 12 || len(anchors)-j == 152 {
			start = i
			break
		}
	}
	selected := rows[start:]
	if opts.deferWork && latest >= 0 {
		selected = (foldOptions{turns: opts.deferTurns, latest: latestRun}).fold(selected)
	}
	limit := 77
	if latest >= 0 {
		newest := 0
		for _, r := range selected {
			if r["position"].(int) >= latest {
				newest++
			}
		}
		if newest > 0 && newest <= 500 {
			limit = 502
		}
	}
	if opts.rowLimit > 0 {
		limit = opts.rowLimit
	}
	selected = selected[max(0, len(selected)-limit):]
	if len(rows) > 0 && (len(selected) == 0 || selected[len(selected)-1]["sourceItemId"] != rows[len(rows)-1]["sourceItemId"]) {
		selected = append(slices.Clone(selected), rows[len(rows)-1])
	}
	deps := interruptDependencies(rows, selected)
	if len(deps) > 0 {
		selected = append(deps, selected...)
		slices.SortStableFunc(selected, func(a, b object) int { return a["position"].(int) - b["position"].(int) })
	}
	return renumberRows(selected)
}

func (s *Server) boundedSnapshot(id string, opts snapshotOptions) (object, error) {
	if err := s.ensureLegacyTranscript(id); err != nil {
		return nil, err
	}
	tx, err := s.exportReaders.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	index, err := readHistoryIndexMode(tx, id, map[string]bool{}, opts.deferWork && opts.deferTurns)
	if err != nil {
		return nil, err
	}
	t := index["thread"].(object)
	if t["deletedAt"] != nil {
		return nil, sql.ErrNoRows
	}
	rows := snapshotIndexWindow(index["visibleTurnItems"].([]object), opts, latestStartedRun(index))
	rows, err = materializeHistory(tx, rows)
	if err != nil {
		return nil, err
	}
	p := object{"thread": t, "visibleTurnItems": rows, "updatedAt": t["updatedAt"]}
	var latest any
	local := []object{}
	for _, r := range rows {
		if r["visibility"] == "local" || r["sourceThreadId"] == id {
			item := r["item"].(object)
			local = append(local, item)
			latest = item["ordinal"]
		}
	}
	if err = boundedRecords(tx, id, p, local, opts.pruneMessages); err != nil {
		return nil, err
	}
	sortTimelineMessages(p["messages"].([]object), local)
	p["turnItems"] = local
	for i, c := range p["checkpoints"].([]object) {
		p["checkpoints"].([]object)[i] = capCheckpoint(c)
	}
	for _, h := range p["contextHandoffs"].([]object) {
		delete(h, "history")
		delete(h, "delivery")
		h["summaryText"] = ""
	}
	seq, err := threadSequence(tx, id)
	if err != nil {
		return nil, err
	}
	out, err := boundProjection(tx, p, seq, latest, opts)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}

func boundProjection(tx *sql.Tx, p object, seq int64, latest any, opts snapshotOptions) (object, error) {
	local := p["turnItems"].([]object)
	pending := map[string]bool{}
	for _, r := range p["runtimeRequests"].([]object) {
		if r["status"] == "pending" {
			pending[rawString(r, "id")] = true
		}
	}
	retain := func(m object) bool {
		return m["type"] == "run_interrupt_request" || ((m["type"] == "user_input_request" || m["type"] == "approval_request") && pending[rawString(m, "requestId")])
	}
	var reserve int64
	for _, m := range local {
		if retain(m) {
			reserve += jsJSONBytes(m)
		}
	}
	control := maps.Clone(p)
	for _, key := range []string{"turnItems", "visibleTurnItems", "messages"} {
		control[key] = []object{}
	}
	ordinals := map[string]float64{}
	for _, r := range p["runs"].([]object) {
		ordinals[rawString(r, "id")] = r["ordinal"].(float64)
	}
	var latestTodo object
	ordinal := -1.0
	for _, v := range p["plans"].([]object) {
		if n, ok := ordinals[rawString(v, "runId")]; ok && n >= ordinal && v["kind"] == "todo_list" && v["status"] != "superseded" {
			latestTodo = v
			ordinal = n
		}
	}
	keepPlan := func(v object) bool { return v["status"] == "active" || v["id"] == latestTodo["id"] }
	keepHandoff := func(v object) bool { return v["status"] == "pending" || v["status"] == "ready" }
	control["plans"] = slices.Clone(p["plans"].([]object))
	filterRecords(control, "plans", keepPlan)
	control["contextHandoffs"] = slices.Clone(p["contextHandoffs"].([]object))
	filterRecords(control, "contextHandoffs", keepHandoff)
	policy := recentPolicy
	policy.bytes = max(int64(0), policy.bytes/2-reserve, policy.bytes-reserve-jsJSONBytes(control)-1024)
	id := p["thread"].(object)["id"]
	isLocal := func(r object) bool { return r["visibility"] == "local" || r["sourceThreadId"] == id }
	w := selectWindow(p["visibleTurnItems"].([]object), seq, policy, func(r object) int64 {
		n := jsJSONBytes(r)
		if isLocal(r) {
			n += jsJSONBytes(r["item"])
		}
		return n
	})
	p["visibleTurnItems"] = renumberRows(w.rows)
	items := []object{}
	visible := map[string]bool{}
	for _, r := range w.rows {
		if isLocal(r) {
			item := r["item"].(object)
			items = append(items, item)
			visible[rawString(item, "id")] = true
		}
	}
	count := len(items)
	for _, m := range local {
		if !visible[rawString(m, "id")] && retain(m) {
			items = append(items, m)
		}
	}
	msgIDs, runIDs, planIDs, handoffIDs := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, m := range items {
		msgIDs[rawString(m, "messageId")] = true
		planIDs[rawString(m, "planId")] = true
		handoffIDs[rawString(m, "contextHandoffId")] = true
	}
	runs := p["runs"].([]object)
	for i, r := range runs {
		if activeRun(r) || i == len(runs)-1 {
			msgIDs[rawString(r, "userMessageId")] = true
			runIDs[rawString(r, "id")] = true
		}
	}
	if opts.pruneMessages {
		messages, err := readWindowMessages(tx, p, items)
		if err != nil {
			return nil, err
		}
		sortTimelineMessages(messages, local)
		p["messages"] = messages
	} else {
		filterRecords(p, "messages", func(m object) bool {
			return msgIDs[rawString(m, "id")] || (m["runId"] != nil && runIDs[rawString(m, "runId")]) || m["delegatedCompletion"] != nil || m["workflowScript"] == true
		})
	}
	filterRecords(p, "plans", func(m object) bool {
		if keepPlan(m) {
			return true
		}
		if !planIDs[rawString(m, "id")] {
			return false
		}
		if m["kind"] == "proposed_plan" {
			m["markdown"] = ""
		} else {
			delete(m, "explanation")
		}
		m["detailInTurnItem"] = true
		return true
	})
	filterRecords(p, "contextHandoffs", func(m object) bool {
		if keepHandoff(m) {
			return true
		}
		if !handoffIDs[rawString(m, "id")] {
			return false
		}
		m["detailInTurnItem"] = true
		return true
	})
	p["turnItems"] = items
	if opts.compactBodies {
		compactHistoryBodies(p, "visibleTurnItems")
	}
	if opts.dedupe {
		dedupeProjectionBodies(p)
	}
	out := object{"snapshotSequence": seq, "historyCursor": w.cursor, "hasMoreHistory": w.cursor != nil, "latestLocalTurnOrdinal": latest, "projection": p}
	if opts.compactItems && count > 0 {
		p["turnItems"] = items[count:]
		out["turnItemsOmitLocalVisible"] = true
	}
	if opts.compactIDs {
		compactRecordIDs(out)
	}
	return out, nil
}

func dedupeProjectionBodies(p object) {
	byID := func(field string) map[string]object {
		out := map[string]object{}
		for _, v := range p[field].([]object) {
			out[rawString(v, "id")] = v
		}
		return out
	}
	messages, checks, agents := byID("messages"), byID("checkpoints"), byID("subagents")
	dedupe := func(m object) {
		switch m["type"] {
		case "user_message", "assistant_message":
			if s := rawString(m, "text"); s != "" && messages[rawString(m, "messageId")]["text"] == s {
				m["text"] = ""
				m["textOmitted"] = true
			}
		case "checkpoint":
			if f, ok := m["files"].([]any); ok && len(f) > 0 && reflect.DeepEqual(f, checks[rawString(m, "checkpointId")]["files"]) {
				m["files"] = []any{}
				m["filesOmitted"] = true
			}
		case "subagent":
			a := agents[rawString(m, "subagentId")]
			if m["prompt"] != "" && m["prompt"] == a["prompt"] {
				m["prompt"] = ""
				m["promptOmitted"] = true
			}
			if m["result"] != nil && m["result"] == a["result"] {
				m["result"] = nil
				m["resultOmitted"] = true
			}
		}
	}
	for _, r := range p["visibleTurnItems"].([]object) {
		if r["visibility"] == "local" || r["sourceThreadId"] == p["thread"].(object)["id"] {
			dedupe(r["item"].(object))
		}
	}
	for _, m := range p["turnItems"].([]object) {
		dedupe(m)
	}
}

func compactRecordIDs(out object) {
	ids := []any{}
	refs := map[any]int{}
	ref := func(v any) any {
		switch v.(type) {
		case string, float64:
		default:
			return v
		}
		if i, ok := refs[v]; ok {
			return i
		}
		i := len(ids)
		ids = append(ids, v)
		refs[v] = i
		return i
	}
	record := func(m object, keys []string) object {
		r := maps.Clone(m)
		for _, key := range keys {
			v, ok := m[key]
			if !ok {
				continue
			}
			if strings.HasSuffix(key, "Ids") {
				if values, ok := v.([]any); ok {
					a := slices.Clone(values)
					for i, x := range a {
						a[i] = ref(x)
					}
					r[key] = a
				}
			} else {
				r[key] = ref(v)
			}
		}
		return r
	}
	records := func(c object, key, schema string) {
		values, ok := c[key].([]object)
		if !ok {
			return
		}
		result := make([]object, len(values))
		for i, v := range values {
			if key == "items" || key == "visibleTurnItems" {
				row := record(v, []string{"sourceThreadId", "sourceItemId"})
				item := v["item"].(object)
				row["item"] = record(item, storageContracts.Nodes[itemShapes[rawString(item, "type")]].IDKeys)
				result[i] = row
				continue
			}
			n := storageContracts.Roots[schema]
			if key == "turnItems" {
				n = itemShapes[rawString(v, "type")]
			}
			keys := storageContracts.Nodes[n].IDKeys
			if len(keys) == 0 {
				for _, i := range storageContracts.Nodes[n].Members {
					keys = append(keys, storageContracts.Nodes[i].IDKeys...)
				}
			}
			result[i] = record(v, keys)
		}
		c[key] = result
	}
	if p, ok := out["projection"].(object); ok {
		p["thread"] = record(p["thread"].(object), storageContracts.Nodes[storageContracts.Roots["OrchestrationV2AppThreadJson"]].IDKeys)
		for _, c := range collections {
			records(p, c.field, c.schema)
		}
		records(p, "visibleTurnItems", "")
	} else {
		records(out, "items", "")
		records(out, "subagents", "OrchestrationV2SubagentJson")
	}
	out["ids"] = ids
}
