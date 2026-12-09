package server

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"slices"
	"strings"
)

var errInvalidHistoryCursor = errors.New("invalid history cursor")

type historyCursor struct {
	Version           int      `json:"v"`
	Sequence          int64    `json:"seq"`
	Thread            string   `json:"st"`
	Item              string   `json:"si"`
	Position          float64  `json:"p"`
	Ordinal           *float64 `json:"o,omitempty"`
	Inclusive         bool     `json:"inclusive,omitempty"`
	DeferredTurn      bool     `json:"dt,omitempty"`
	DeferredSubagents *bool    `json:"ds,omitempty"`
}

func cursorFor(row object, seq int64, position float64, inclusive bool) string {
	c := historyCursor{Version: 1, Sequence: seq, Thread: rawString(row, "sourceThreadId"), Item: rawString(row, "sourceItemId"), Position: position, Inclusive: inclusive}
	if !inclusive && row["visibility"] == "local" {
		ordinal := rowOrdinal(row)
		c.Ordinal = &ordinal
	}
	return encodeHistoryCursor(c)
}
func encodeHistoryCursor(c historyCursor) string {
	b, _ := json.Marshal(c)
	s, _ := legacyJSONStringify(b)
	return base64.RawURLEncoding.EncodeToString([]byte(s))
}

func decodeCursor(value string) (historyCursor, error) {
	var c historyCursor
	if jsLength(value) > 4096 {
		return c, errInvalidHistoryCursor
	}
	value, _, _ = strings.Cut(value, "=")
	value = strings.Map(func(r rune) rune {
		switch {
		case r == '+':
			return '-'
		case r == '/':
			return '_'
		case r == '_' || r == '-' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9':
			return r
		}
		return -1
	}, value)
	if len(value)%4 == 1 {
		value = value[:len(value)-1]
	}
	b, err := base64.RawURLEncoding.DecodeString(value)
	var m object
	if err != nil || json.Unmarshal(b, &m) != nil {
		return c, errInvalidHistoryCursor
	}
	c.Thread, c.Item = rawString(m, "st"), rawString(m, "si")
	p, pok := m["p"].(float64)
	seq, sok := m["seq"].(float64)
	if m["v"] != float64(1) || c.Thread == "" || c.Item == "" || !pok || !sok || p < 0 || seq < 0 || p != math.Trunc(p) || seq != math.Trunc(seq) {
		return c, errInvalidHistoryCursor
	}
	if v, ok := m["inclusive"]; ok {
		b, ok := v.(bool)
		if !ok {
			return c, errInvalidHistoryCursor
		}
		c.Inclusive = b
	}
	if o, ok := m["o"]; ok {
		ord, valid := o.(float64)
		if !valid || ord < 0 || math.Trunc(ord) != ord {
			return c, errInvalidHistoryCursor
		}
		c.Ordinal = &ord
	}
	if v, ok := m["dt"]; ok {
		flag, valid := v.(bool)
		if !valid {
			return c, errInvalidHistoryCursor
		}
		c.DeferredTurn = flag
	}
	if v, ok := m["ds"]; ok {
		flag, valid := v.(bool)
		if !valid {
			return c, errInvalidHistoryCursor
		}
		c.DeferredSubagents = &flag
	}
	c.Position = p
	return c, nil
}

func cursorEnd(rows []object, c historyCursor) int {
	for i, row := range rows {
		if row["sourceThreadId"] == c.Thread && row["sourceItemId"] == c.Item {
			if c.Inclusive {
				return i + 1
			}
			return i
		}
	}
	if c.Ordinal != nil {
		for i, row := range rows {
			ord := rowOrdinal(row)
			if row["visibility"] == "local" && row["sourceThreadId"] == c.Thread && (ord > *c.Ordinal || ord == *c.Ordinal && rawString(row, "sourceItemId") >= c.Item) {
				return i
			}
		}
		return len(rows)
	}
	for i, row := range rows {
		if c.Inclusive {
			if row["sourceThreadId"] == c.Thread && rowOrdinal(row) > c.Position {
				return i
			}
		} else if float64(row["position"].(int)) >= c.Position {
			return i
		}
	}
	return len(rows)
}

func rowOrdinal(row object) float64 {
	switch v := row["item"].(object)["ordinal"].(type) {
	case float64:
		return v
	case int:
		return float64(v)
	}
	return float64(row["position"].(int))
}

func turnStart(item object) bool {
	return item["type"] == "user_message" && (item["inputIntent"] == "turn_start" || item["inputIntent"] == "queued_turn")
}
func userTurn(row object) bool {
	item := row["item"].(object)
	return turnStart(item) && item["createdBy"] == "user"
}
func conversationRow(row object) bool {
	switch row["item"].(object)["type"] {
	case "command_execution", "reasoning", "file_change", "dynamic_tool":
		return false
	}
	return true
}

type pagePolicy struct {
	users, rows, turnRows int
	bytes                 int64
	rawTurns              int
	trimUnmatched         bool
}

var recentPolicy = pagePolicy{10, 75, 500, 1 << 20, 150, true}
var olderPolicy = pagePolicy{40, 150, 1000, 2 << 20, 300, false}

type historyWindow struct {
	rows   []object
	cursor any
}

func selectWindow(rows []object, seq int64, policy pagePolicy, cost func(object) int64) historyWindow {
	started := map[string]bool{}
	starts := make([]bool, len(rows))
	limit := policy.rows
	human := false
	for i, row := range rows {
		item := row["item"].(object)
		if userTurn(row) {
			limit = policy.turnRows
			human = true
		}
		if item["type"] != "notification" && item["type"] != "user_message" {
			continue
		}
		run := rawString(item, "runId")
		starts[i] = turnStart(item) || (item["type"] == "notification" && run != "" && !started[run])
		started[run] = true
	}
	start := len(rows)
	users, turns := 0, 0
	var size int64
	for start > 0 {
		row := rows[start-1]
		if start < len(rows) && (len(rows)-start >= limit || (human && (users >= policy.users || turns >= policy.rawTurns))) {
			break
		}
		var n int64
		if cost != nil {
			n = cost(row)
		}
		if start < len(rows) && size+n > policy.bytes {
			break
		}
		start--
		size += n
		if userTurn(row) {
			users++
		}
		if starts[start] {
			turns++
		}
	}
	if users == 0 && policy.trimUnmatched {
		start = max(start, len(rows)-policy.rows)
	}
	w := historyWindow{rows: rows[start:]}
	if start > 0 && start < len(rows) {
		w.cursor = cursorFor(rows[start], seq, float64(rows[start]["position"].(int)), false)
	}
	return w
}

func renumberRows(rows []object) []object {
	out := make([]object, len(rows))
	for i, row := range rows {
		out[i] = maps.Clone(row)
		out[i]["position"] = i
	}
	return out
}

func targetedPolicy(rows []object, end int, target string) pagePolicy {
	if target != "" {
		for i, row := range rows[:end] {
			item := asObject(row["item"])
			id := item["messageId"]
			if id == nil {
				id = item["id"]
			}
			if id == target {
				users := 0
				for _, r := range rows[i:end] {
					if userTurn(r) {
						users++
					}
				}
				if !userTurn(row) {
					users++
				}
				return pagePolicy{users, 4000, 4000, 8 << 20, 4001, false}
			}
		}
	}
	return olderPolicy
}

func workItem(item object) bool {
	if item["status"] != "completed" || item["persistentOutput"] == true {
		return false
	}
	switch item["type"] {
	case "command_execution", "reasoning", "file_change", "file_search", "web_search", "dynamic_tool":
		return true
	}
	return false
}

type foldOptions struct {
	turns          bool
	latest, target string
	subagents      *bool
}

type foldGroupKey struct {
	key     foldRunKey
	attempt string
	segment int
}

func (o foldOptions) groups(rows []object) map[foldGroupKey][]int {
	groups := map[foldGroupKey][]int{}
	blocked := map[string]bool{}
	for _, r := range rows {
		item := asObject(r["item"])
		if (item["type"] == "run_interrupt_request" || item["type"] == "run_interrupt_result") && item["status"] != "cancelled" || item["type"] == "error" && item["status"] == "failed" && item["parentItemId"] == nil {
			blocked[rawString(item, "runId")] = true
		}
	}
	var info map[foldRunKey]*foldRun
	if o.turns {
		info = foldRunInfo(rows)
	}
	segments := map[foldRunKey]int{}
	for i, r := range rows {
		item := asObject(r["item"])
		key := foldKey(r)
		if key.run == "" || blocked[key.run] {
			continue
		}
		if item["type"] == "user_message" {
			segments[key]++
		}
		work := workItem(item) && (item["runStatus"] == "completed" || item["attemptStatus"] == "superseded")
		eligible := work
		if run := info[key]; !work && run != nil && item["runStatus"] == "completed" && item["attemptStatus"] != "superseded" && !run.streaming && (run.terminal < 0 || i < run.terminal) {
			switch item["type"] {
			case "assistant_message":
				eligible = item["status"] == "completed" && item["delivery"] != "async" && item["attached"] != float64(1) && !run.keep[rawString(r, "sourceItemId")]
			case "checkpoint":
				eligible = run.terminal >= 0
			case "subagent":
				eligible = item["workflowAgent"] != float64(1)
				if o.subagents != nil {
					eligible = eligible && *o.subagents
				} else {
					eligible = eligible && !run.live && key.run != o.latest
				}
			}
		}
		g := foldGroupKey{key, rawString(item, "attemptId"), segments[key]}
		if eligible && (work || len(groups[g]) > 0) {
			groups[g] = append(groups[g], i)
		}
	}
	return groups
}
func (o foldOptions) fold(rows []object) []object {
	out := slices.Clone(rows)
	for _, group := range o.groups(rows) {
		if len(group) <= 150 {
			continue
		}
		tail := rows[group[len(group)-1]]
		ordinal := rowOrdinal(tail)
		first := maps.Clone(rows[group[0]])
		item := maps.Clone(asObject(first["item"]))
		first["item"] = item
		c := historyCursor{Version: 1, Thread: rawString(tail, "sourceThreadId"), Item: rawString(tail, "sourceItemId"), Position: ordinal, Inclusive: true}
		subagents, marker := false, false
		for _, i := range group[1:] {
			r := rows[i]
			m := asObject(r["item"])
			if !workItem(m) {
				c.DeferredTurn = true
			}
			subagents = subagents || m["type"] == "subagent"
			if o.target != "" && (r["sourceItemId"] == o.target || m["messageId"] == o.target) {
				continue
			}
			out[i] = nil
			marker = marker || m["type"] == "assistant_message" || m["type"] == "subagent"
		}
		if c.DeferredTurn {
			c.DeferredSubagents = &subagents
		}
		dep := object{"cursor": encodeHistoryCursor(c), "itemCount": len(group), "lastOrdinal": ordinal}
		if marker {
			dep["deferredTurn"] = true
		}
		item["deferredWork"] = dep
		out[group[0]] = first
	}
	return slices.DeleteFunc(out, func(r object) bool { return r == nil })
}
func workPage(rows []object, target string) ([]object, error) {
	start := slices.IndexFunc(rows, func(r object) bool { return r["sourceItemId"] == target })
	if start < 0 {
		return nil, errors.New("work group not found")
	}
	anchor := rows[start]
	a := anchor["item"].(object)
	out := []object{}
	for _, row := range rows[start:] {
		item := row["item"].(object)
		if row["sourceThreadId"] == anchor["sourceThreadId"] && item["runId"] == a["runId"] && item["attemptId"] == a["attemptId"] && workItem(item) {
			out = append(out, row)
		}
	}
	return out, nil
}

func interruptDependencies(all, rows []object) []object {
	runs := map[string]bool{}
	for _, row := range rows {
		item := row["item"].(object)
		if item["type"] == "run_interrupt_result" && item["runId"] != nil {
			runs[rawString(item, "runId")] = true
		}
	}
	for _, row := range rows {
		item := row["item"].(object)
		if item["type"] == "run_interrupt_request" {
			delete(runs, rawString(item, "runId"))
		}
	}
	var out []object
	if len(runs) > 0 {
		for _, row := range all {
			item := row["item"].(object)
			if item["type"] == "run_interrupt_request" && runs[rawString(item, "runId")] {
				out = append(out, row)
			}
		}
	}
	return out
}

func (s *Server) historyPage(id string, c historyCursor, target, view string, deferred, turns bool) (object, error) {
	if err := s.ensureLegacyTranscript(id); err != nil {
		return nil, err
	}
	tx, err := s.exportReaders.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	p, err := readHistoryIndexMode(tx, id, map[string]bool{}, turns || c.DeferredTurn)
	if err != nil {
		return nil, err
	}
	if p["thread"].(object)["deletedAt"] != nil {
		return nil, sql.ErrNoRows
	}
	seq, err := threadSequence(tx, id)
	if err != nil {
		return nil, err
	}
	all := p["visibleTurnItems"].([]object)
	end := cursorEnd(all, c)
	policy := targetedPolicy(all, end, target)
	rows := all[:end]
	if view == "work" {
		policy = olderPolicy
		if c.DeferredTurn {
			include := c.DeferredSubagents == nil || *c.DeferredSubagents
			var groupRows []object
			for _, group := range (foldOptions{turns: true, subagents: &include}).groups(all) {
				if group[0] >= end || all[group[0]]["sourceItemId"] != target {
					continue
				}
				for _, i := range group {
					if i < end {
						groupRows = append(groupRows, all[i])
					}
				}
				break
			}
			if len(groupRows) == 0 {
				return nil, errInvalidHistoryCursor
			}
			rows = groupRows
		} else {
			rows, err = workPage(rows, target)
		}
		if err != nil {
			return nil, err
		}
	} else if deferred && view != "conversation" {
		rows = (foldOptions{turns: turns, target: target, latest: latestStartedRun(p)}).fold(all)
		if end < len(all) {
			if cutoff := slices.IndexFunc(rows, func(r object) bool { return r["position"].(int) >= end }); cutoff >= 0 {
				rows = rows[:cutoff]
			}
		}
	}
	idx := selectWindow(rows, seq, policy, nil)
	rows = idx.rows
	if view == "conversation" && len(rows) > 0 && slices.ContainsFunc(all[:rows[len(rows)-1]["position"].(int)+1], userTurn) {
		rows = slices.DeleteFunc(slices.Clone(rows), func(r object) bool { return !conversationRow(r) })
	}
	rows, err = materializeHistory(tx, rows)
	if err != nil {
		return nil, err
	}
	w := selectWindow(rows, seq, policy, func(r object) int64 { return jsJSONBytes(r) })
	var deps []object
	if view != "work" {
		deps, err = materializeHistory(tx, interruptDependencies(all, w.rows))
		if err != nil {
			return nil, err
		}
	}
	rows = renumberRows(append(deps, w.rows...))
	if view == "conversation" {
		rows = slices.DeleteFunc(rows, func(r object) bool { return !conversationRow(r) })
	}
	next := w.cursor
	if next == nil {
		next = idx.cursor
	}
	out := object{"snapshotSequence": seq, "items": rows, "hasMoreHistory": next != nil, "nextCursor": next}
	if view == "work" && c.DeferredTurn {
		out["deferredTurn"] = true
		if next != nil {
			issued, err := decodeCursor(next.(string))
			if err != nil {
				return nil, err
			}
			issued.Sequence = seq
			issued.Version = 1
			issued.DeferredTurn = true
			include := c.DeferredSubagents == nil || *c.DeferredSubagents
			issued.DeferredSubagents = &include
			out["nextCursor"] = encodeHistoryCursor(issued)
		}
	}
	var agents []string
	for _, row := range rows {
		item := row["item"].(object)
		if row["sourceThreadId"] == id && item["type"] == "subagent" {
			agents = append(agents, rawString(item, "subagentId"))
		}
	}
	if len(agents) > 0 {
		agents, err := storedObjects(tx, "OrchestrationV2SubagentJson", "SELECT payload_json FROM orchestration_v2_projection_subagents WHERE thread_id=? AND subagent_id IN (SELECT value FROM json_each(?)) ORDER BY coalesce(started_at,''),subagent_id", id, jsonValue(agents))
		if err != nil {
			return nil, err
		}
		if len(agents) > 0 {
			out["subagents"] = agents
		}
	}
	return out, tx.Commit()
}
