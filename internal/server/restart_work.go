package server

import (
	"cmp"
)

func restartLabel(value string, limit int) string {
	label := compactWhitespace(value)
	if jsLength(label) <= limit {
		return label
	}
	return utf16Prefix(label, limit-1) + "…"
}

func restartLabelWithID(name, fallback, suffix string) string {
	n := 160 - jsLength(suffix)
	if n < 2 {
		return restartLabel(fallback+suffix, 160)
	}
	return cmp.Or(restartLabel(name, n), restartLabel(fallback, n)) + suffix
}

type restartWork struct {
	order     []string
	entries   map[string][]object
	nativeIDs map[string]bool
}

func (w *restartWork) add(provider string, row object) {
	if provider == "" {
		return
	}
	if _, ok := w.entries[provider]; !ok {
		w.order = append(w.order, provider)
	}
	w.entries[provider] = append(w.entries[provider], row)
}

func (w *restartWork) recordItem(it, run object, providers map[string]object) {
	owner := cmp.Or(rawString(it, "providerThreadId"), rawString(run, "providerThreadId"))
	native := asObject(it["nativeItemRef"])
	nativeID := rawString(native, "nativeId")
	entry := object{"id": it["id"]}
	switch it["type"] {
	case "subagent":
		var suffix string
		if it["origin"] == "provider_native" {
			owner = cmp.Or(rawString(run, "providerThreadId"), owner)
			id := nativeID
			if it["providerThreadId"] != owner {
				p := providers[rawString(it, "providerThreadId")]
				id = cmp.Or(rawString(asObject(p["nativeThreadRef"]), "nativeId"), id)
			}
			if id != "" {
				suffix = " (id " + id + ")"
				if native["driver"] == "claudeAgent" {
					suffix = " (id " + id + "; resume it with SendMessage to '" + id + "')"
				}
			}
		}
		entry["kind"], entry["label"] = "subagent", restartLabelWithID(cmp.Or(compactWhitespace(rawString(it, "title")), rawString(it, "prompt")), "subagent", suffix)
	case "command_execution":
		entry["kind"] = "shell"
		if it["monitor"] == true {
			entry["kind"] = "monitor"
		}
		entry["label"] = cmp.Or(restartLabel(rawString(it, "input"), 160), restartLabel(rawString(it, "title"), 160), "background command")
		if it["completionWake"] == "always" {
			entry["awaited"] = true
		}
	case "dynamic_tool":
		entry["kind"] = "task"
		if asObject(it["input"])["persistent"] == true {
			entry["kind"] = "monitor"
		}
		entry["label"] = cmp.Or(restartLabel(rawString(it, "title"), 160), restartLabel(rawString(it, "toolName"), 160), "background tool")
	default:
		return
	}
	w.add(owner, entry)
	if nativeID != "" {
		w.nativeIDs[nativeID] = true
	}
}

func (w *restartWork) recordRoster(p object) {
	if p["ownerNodeId"] != nil {
		return
	}
	for _, v := range arrayField(p, "pendingBackgroundTasks") {
		t := asObject(v)
		id, parent := rawString(t, "taskId"), rawString(t, "parentTaskId")
		if w.nativeIDs[id] || w.nativeIDs[parent] {
			continue
		}
		w.nativeIDs[id] = true
		kind := rawString(t, "kind")
		entry := object{"id": id}
		if parent != "" {
			entry["id"], entry["kind"], entry["label"] = parent, "subagent", restartLabelWithID(rawString(t, "description"), "background task", " (subagent "+parent+")")
		} else {
			if kind == "command" {
				kind = "shell"
			} else if kind == "background_task" {
				kind = "task"
			}
			desc := restartLabel(rawString(t, "description"), 160)
			label := id
			if desc != "" {
				label = desc + " (id " + id + ")"
			}
			entry["kind"], entry["label"] = kind, cmp.Or(restartLabel(label, 160), "background task")
			if t["awaited"] == true {
				entry["awaited"] = true
			}
		}
		w.add(rawString(p, "id"), entry)
	}
}

func (w *restartWork) changes(runs []object, ts string) []threadChange {
	latest := map[string]object{}
	for _, r := range runs {
		if r["status"] == "queued" || r["status"] == "rolled_back" || r["startedAt"] == nil && r["restartContinuationOfRunId"] == nil {
			continue
		}
		key := rawString(r, "providerThreadId")
		prev := latest[key]
		// Runs are in ordinal order, so the current row wins equal finish times.
		if prev == nil || r["completedAt"] == nil || prev["completedAt"] != nil && settlementDate(r, "completedAt") >= settlementDate(prev, "completedAt") {
			latest[key] = r
		}
	}
	var changes []threadChange
	for _, key := range w.order {
		r := latest[key]
		if r == nil {
			continue
		}
		current := arrayField(r, "restartCancelledBackgroundWork")
		seen := map[string]bool{}
		identity := func(e object) string {
			return cmp.Or(rawString(e, "id"), rawString(e, "kind")+"\x00"+rawString(e, "label"))
		}
		for _, v := range current {
			seen[identity(asObject(v))] = true
		}
		for _, v := range w.entries[key] {
			id := identity(v)
			if !seen[id] {
				current = append(current, v)
				seen[id] = true
			}
		}
		changes = append(changes, threadChange{"run.background-work-cancelled", ts, object{"runId": r["id"], "restartCancelledBackgroundWork": current}, changeMeta(r["id"], nil, r["providerInstanceId"], nil), nil})
	}
	return changes
}
