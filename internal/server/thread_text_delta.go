package server

import (
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"
)

// Each subscription keeps at most 32 active records of each kind.
type textDeltaEncoder struct{ records map[string][]object }

func (e *textDeltaEncoder) previous(target, id string) object {
	for _, r := range e.records[target] {
		if r["id"] == id {
			return r
		}
	}
	return nil
}
func textField(target string, r object) string {
	if target == "plan" || (target == "turn-item" && r["type"] == "proposed_plan") {
		return "markdown"
	}
	return "text"
}
func deltaBaseline(target string, r object) bool {
	switch target {
	case "plan":
		return r["kind"] == "proposed_plan" && (r["status"] == "draft" || r["status"] == "active")
	case "turn-item":
		return (r["type"] == "reasoning" || r["type"] == "proposed_plan" || r["type"] == "assistant_message" && r["textOmitted"] != true) && r["streaming"] == true && r["status"] == "running"
	case "message":
		return r["streaming"] == true
	}
	return false
}
func (e *textDeltaEncoder) record(target string, r object) {
	rows := slices.DeleteFunc(e.records[target], func(old object) bool { return old["id"] == r["id"] })
	if deltaBaseline(target, r) {
		rows = append(rows, r)
		if len(rows) > 32 {
			rows = slices.Delete(rows, 0, 1)
		}
	}
	e.records[target] = rows
}
func (e *textDeltaEncoder) seed(snap object) {
	e.records = map[string][]object{}
	p := asObject(snap["projection"])
	texts := map[string]string{}
	for _, m := range providerRows(p["messages"]) {
		e.record("message", m)
		texts[rawString(m, "id")] = rawString(m, "text")
	}
	for _, plan := range providerRows(p["plans"]) {
		e.record("plan", plan)
	}
	seed := func(r object) {
		if r["textOmitted"] == true {
			v, ok := texts[rawString(r, "messageId")]
			if !ok {
				return
			}
			r = maps.Clone(r)
			delete(r, "textOmitted")
			r["text"] = v
		}
		e.record("turn-item", r)
	}
	for _, r := range providerRows(p["turnItems"]) {
		seed(r)
	}
	if snap["turnItemsOmitLocalVisible"] == true {
		for _, row := range providerRows(p["visibleTurnItems"]) {
			if row["visibility"] == "local" || row["sourceThreadId"] == asObject(p["thread"])["id"] {
				seed(asObject(row["item"]))
			}
		}
	}
}
func equalDeltaTime(a, b any) bool {
	if a == b {
		return true
	}
	sa, ok := a.(string)
	sb, ok2 := b.(string)
	if !ok || !ok2 {
		return false
	}
	left, x := time.Parse(time.RFC3339Nano, sa)
	right, y := time.Parse(time.RFC3339Nano, sb)
	return x == nil && y == nil && left.UnixMilli() == right.UnixMilli()
}
func (e *textDeltaEncoder) match(frame object, target string) object {
	event := asObject(frame["event"])
	r := asObject(event["payload"])
	prior := e.previous(target, rawString(r, "id"))
	if prior == nil || len(r) != len(prior) {
		return nil
	}
	field := textField(target, r)
	whole, ok := r[field].(string)
	base, ok2 := prior[field].(string)
	if !ok || !ok2 || !strings.HasPrefix(whole, base) {
		return nil
	}
	ignore := []string{field}
	switch target {
	case "message":
		ignore = append(ignore, "updatedAt", "streaming")
	case "plan":
		if !deltaBaseline(target, r) {
			return nil
		}
	case "turn-item":
		if r["type"] != prior["type"] || r["textOmitted"] == true {
			return nil
		}
		if r["streaming"] == true {
			if r["status"] != "running" || !equalDeltaTime(r["completedAt"], prior["completedAt"]) {
				return nil
			}
		} else if r["status"] != "completed" || r["completedAt"] == nil || !equalDeltaTime(r["completedAt"], r["updatedAt"]) {
			return nil
		}
		ignore = append(ignore, "updatedAt", "streaming", "status", "completedAt")
	}
	for k, v := range prior {
		next, ok := r[k]
		if !ok || !slices.Contains(ignore, k) && !reflect.DeepEqual(v, next) {
			return nil
		}
	}
	d := object{"kind": "text-delta", "target": target, "sequence": frame["sequence"], "id": r["id"], "offset": jsLength(base), "chunk": whole[len(base):], "occurredAt": event["occurredAt"]}
	if target != "plan" {
		if !equalDeltaTime(r["updatedAt"], event["occurredAt"]) {
			d["updatedAt"] = r["updatedAt"]
		}
		if r["streaming"] != true {
			d["done"] = true
		}
	}
	return d
}
func deltaTarget(event object) string {
	switch event["type"] {
	case "message.updated":
		return "message"
	case "plan.updated":
		return "plan"
	case "turn-item.updated":
		return "turn-item"
	}
	return ""
}
func (e *textDeltaEncoder) encode(frames []object) []object {
	out := make([]object, 0, len(frames))
	for i := 0; i < len(frames); i++ {
		f := frames[i]
		event := asObject(f["event"])
		if event["type"] == "thread.deleted" {
			clear(e.records)
		}
		target := deltaTarget(event)
		if target == "" {
			out = append(out, f)
			continue
		}
		r := asObject(event["payload"])
		d := e.match(f, target)
		e.record(target, r)
		if d == nil {
			out = append(out, f)
			continue
		}
		if target != "turn-item" && i+1 < len(frames) {
			next := frames[i+1]
			me := asObject(next["event"])
			m := asObject(me["payload"])
			mirror := (target == "message" && m["type"] == "assistant_message" && m["messageId"] == r["id"]) || (target == "plan" && m["type"] == "proposed_plan" && m["planId"] == r["id"])
			if mirror && deltaTarget(me) == "turn-item" && me["threadId"] == event["threadId"] {
				paired := e.match(next, "turn-item")
				if paired != nil && d["chunk"] == paired["chunk"] && d["offset"] == paired["offset"] && d["done"] == paired["done"] {
					e.record("turn-item", m)
					i++
					d["sequence"], d["occurredAt"], d["mirrorItemId"] = next["sequence"], me["occurredAt"], m["id"]
					delete(d, "updatedAt")
					updated := me["occurredAt"]
					if target == "message" {
						updated = r["updatedAt"]
						if !equalDeltaTime(updated, me["occurredAt"]) {
							d["updatedAt"] = updated
						}
					}
					if !equalDeltaTime(m["updatedAt"], updated) {
						d["mirrorUpdatedAt"] = m["updatedAt"]
					}
				}
			}
		}
		out = append(out, d)
	}
	return out
}

type streamUpdateKey struct{ thread, run, event, kind, id string }

func coalesceThreadFrames(frames []object) []object {
	latest := map[streamUpdateKey]int{}
	pending := map[string]streamUpdateKey{}
	for i, f := range frames {
		ev := asObject(f["event"])
		r := asObject(ev["payload"])
		kind := rawString(ev, "type")
		eligible := kind == "message.updated" && r["role"] == "assistant" && r["streaming"] == true
		if kind == "turn-item.updated" && r["status"] == "running" {
			switch r["type"] {
			case "assistant_message", "reasoning":
				eligible = r["streaming"] == true
			case "command_execution", "file_change", "file_search", "web_search", "dynamic_tool":
				eligible = true
			}
		}
		if !eligible {
			clear(latest)
			clear(pending)
			continue
		}
		key := streamUpdateKey{rawString(ev, "threadId"), rawString(ev, "runId"), kind, rawString(r, "type"), rawString(r, "id")}
		if old, ok := pending[kind]; ok && old != key {
			clear(latest)
		}
		pending[kind] = key
		if prev, ok := latest[key]; ok {
			frames[prev] = nil
		}
		latest[key] = i
	}
	return slices.DeleteFunc(frames, func(f object) bool { return f == nil })
}
