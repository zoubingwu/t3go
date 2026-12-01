package server

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
)

func migrationQueries(script string) map[string]string {
	queries := map[string]string{}
	for _, section := range strings.Split(script, "-- query ")[1:] {
		name, query, _ := strings.Cut(section, "\n")
		queries[name] = query
	}
	return queries
}

type settlement struct {
	occurred             string
	cutoff, activityTime int64
	activity             sql.NullString
}

func repairSettlements(tx *sql.Tx, script string) error {
	q := migrationQueries(script)
	sets := map[string][]settlement{}
	rows, err := tx.Query(q["sweeps"])
	if err != nil {
		return err
	}
	for rows.Next() {
		var thread, at string
		if err := rows.Scan(&thread, &at); err != nil {
			rows.Close()
			return err
		}
		cutoff, ok := legacyTime(at)
		if !ok {
			rows.Close()
			return fmt.Errorf("invalid settlement timestamp %q", at)
		}
		sets[thread] = append(sets[thread], settlement{occurred: at, cutoff: cutoff, activityTime: math.MinInt64})
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for thread, repairs := range sets {
		if err := repairThreadSettlements(tx, q, thread, repairs); err != nil {
			return err
		}
	}
	return nil
}

type settlementEvent struct {
	sequence                                int64
	kind, occurred                          string
	turn, created, updated, completed, role sql.NullString
	streaming                               sql.NullInt64
	status, sessionTurn, sessionUpdated     sql.NullString
	checkpoint, turnCount                   sql.NullFloat64
}

type historicalTurn struct {
	status     string
	checkpoint sql.NullFloat64
}
type turnHistory struct {
	active  sql.NullString
	turns   map[string]historicalTurn
	running map[string]bool
	repairs []settlement
}

func (h *turnHistory) record(at string) {
	millis, ok := legacyTime(at)
	if !ok {
		return
	}
	for i := range h.repairs {
		r := &h.repairs[i]
		if millis <= r.cutoff && millis > r.activityTime {
			r.activityTime = millis
			r.activity = sql.NullString{String: at, Valid: true}
		}
	}
}
func (h *turnHistory) set(id string, t historicalTurn) {
	h.turns[id] = t
	if t.status == "running" {
		h.running[id] = true
	} else {
		delete(h.running, id)
	}
}
func (h *turnHistory) session(e settlementEvent) {
	h.active = sql.NullString{}
	if e.status.String == "running" {
		h.active = e.sessionTurn
	}
	ended := e.sessionUpdated.String
	if _, ok := legacyTime(ended); !ok {
		ended = e.occurred
	}
	if h.active.Valid {
		for id := range h.running {
			if id != h.active.String {
				t := h.turns[id]
				t.status = "completed"
				h.set(id, t)
				h.record(ended)
			}
		}
		current, ok := h.turns[h.active.String]
		if !ok || current.status == "interrupted" {
			current.status = "running"
			h.set(h.active.String, current)
			if !ok {
				h.record(e.occurred)
			}
		}
		return
	}
	var status string
	switch e.status.String {
	case "idle", "ready":
		status = "completed"
	case "error":
		status = "error"
	case "stopped", "interrupted":
		status = "interrupted"
	default:
		return
	}
	for id := range h.running {
		t := h.turns[id]
		t.status = status
		h.set(id, t)
		h.record(ended)
	}
}
func (h *turnHistory) apply(e settlementEvent) {
	id := e.turn.String
	turn, known := h.turns[id]
	switch e.kind {
	case "thread.created":
		clear(h.turns)
		clear(h.running)
		h.active = sql.NullString{}
	case "thread.turn-start-requested":
		h.record(e.created.String)
	case "thread.session-set":
		h.session(e)
	case "thread.message-sent":
		if e.role.String != "assistant" || !e.turn.Valid {
			return
		}
		h.record(e.created.String)
		if e.streaming.Valid && e.streaming.Int64 == 0 && h.active != e.turn {
			if !known || turn.status == "running" {
				h.record(e.updated.String)
				turn.status = "completed"
				h.set(id, turn)
			}
		} else if !known {
			h.set(id, historicalTurn{status: "running"})
		}
	case "thread.turn-interrupt-requested":
		if e.turn.Valid {
			h.record(e.created.String)
			turn.status = "interrupted"
			h.set(id, turn)
		}
	case "thread.turn-diff-completed":
		if !e.turn.Valid {
			return
		}
		h.record(e.completed.String)
		if h.active == e.turn {
			if !known {
				turn.status = "running"
			}
		} else if turn.status != "interrupted" {
			turn.status = "completed"
		}
		turn.checkpoint = e.checkpoint
		h.set(id, turn)
	case "thread.reverted":
		for id, t := range h.turns {
			if !t.checkpoint.Valid || t.checkpoint.Float64 > e.turnCount.Float64 {
				delete(h.turns, id)
				delete(h.running, id)
			}
		}
	}
}

func repairThreadSettlements(tx *sql.Tx, q map[string]string, thread string, repairs []settlement) error {
	h := turnHistory{turns: map[string]historicalTurn{}, running: map[string]bool{}, repairs: repairs}
	for _, r := range repairs {
		var last string
		err := tx.QueryRow(q["last_user_message"], thread, r.occurred).Scan(&last)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		h.record(last)
	}
	var after int64
	for {
		rows, err := tx.Query(q["events"], thread, after)
		if err != nil {
			return err
		}
		count := 0
		for rows.Next() {
			var e settlementEvent
			if err := rows.Scan(&e.sequence, &e.kind, &e.occurred, &e.turn, &e.created, &e.updated, &e.completed, &e.role, &e.streaming, &e.status, &e.sessionTurn, &e.sessionUpdated, &e.checkpoint, &e.turnCount); err != nil {
				rows.Close()
				return err
			}
			h.apply(e)
			after = e.sequence
			count++
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if count < 500 {
			break
		}
	}
	for _, r := range repairs {
		for _, name := range []string{"repair_v1_thread", "repair_v2_thread", "repair_v2_event"} {
			if _, err := tx.Exec(q[name], r.activity, thread, r.occurred); err != nil {
				return err
			}
		}
	}
	return nil
}
