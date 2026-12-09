package server

import (
	"maps"
	"reflect"
	"strings"
)

type shellWireOptions struct{ compact, ids bool }

func shellWireInput(p object) shellWireOptions {
	return shellWireOptions{p["compactShell"] == true, p["compactIds"] == true}
}

func emptyShellArray(value any) bool {
	v := reflect.ValueOf(value)
	return v.IsValid() && v.Kind() == reflect.Slice && v.Len() == 0
}

func shellRowWire(row object, project bool) object {
	out := maps.Clone(row)
	if project {
		if out["defaultModelSelection"] == nil {
			delete(out, "defaultModelSelection")
		}
		if emptyShellArray(out["scripts"]) {
			delete(out, "scripts")
		}
		if out["createdAt"] != nil && out["updatedAt"] == out["createdAt"] {
			delete(out, "updatedAt")
		}
		return out
	}
	for _, k := range shellNullFields {
		if out[k] == nil {
			delete(out, k)
		}
	}
	for k, v := range shellValueDefaults {
		if out[k] == v {
			delete(out, k)
		}
	}
	for _, k := range []string{"pendingBackgroundTasks", "providerInstanceHistory"} {
		if emptyShellArray(out[k]) {
			delete(out, k)
		}
	}
	if id := rawString(asObject(row["modelSelection"]), "instanceId"); id != "" && out["providerInstanceId"] == id {
		delete(out, "providerInstanceId")
	}
	if row["visibleItemCount"] == row["itemCount"] {
		delete(out, "visibleItemCount")
	}
	baseline := row["settledAt"]
	if baseline == nil {
		baseline = row["createdAt"]
	}
	if baseline != nil && row["updatedAt"] == baseline {
		delete(out, "updatedAt")
	}
	if lin := asObject(out["lineage"]); lin != nil {
		l := maps.Clone(lin)
		for _, key := range []string{"parentThreadId", "relationshipToParent"} {
			if l[key] == nil {
				delete(l, key)
			}
		}
		if l["rootThreadId"] == row["id"] {
			delete(l, "rootThreadId")
		}
		if len(l) == 0 {
			delete(out, "lineage")
		} else {
			out["lineage"] = l
		}
	}
	return out
}

// Walk the same ordered fields when counting strings and assigning their wire indexes.
func walkShellStrings(rows object, visit func(any) any) {
	fields := func(row object, keys ...string) {
		for _, k := range keys {
			if v, ok := row[k]; ok {
				row[k] = visit(v)
			}
		}
	}
	for _, key := range []string{"projects", "threads", "archivedThreads"} {
		for _, row := range providerRows(rows[key]) {
			selection := "modelSelection"
			if key == "projects" {
				fields(row, "id", "workspaceRoot")
				selection = "defaultModelSelection"
			} else {
				fields(row, "id", "projectId", "providerInstanceId", "branch", "worktreePath", "activeProviderThreadId", "latestRunId", "activeRunId")
			}
			fields(asObject(row[selection]), "instanceId", "model")
			fields(asObject(row["lineage"]), "parentThreadId", "rootThreadId")
			for i, v := range arrayField(row, "providerInstanceHistory") {
				row["providerInstanceHistory"].([]any)[i] = visit(v)
			}
		}
	}
	for _, group := range []object{asObject(rows["olderSettled"]), rows} {
		for _, row := range providerRows(group["counts"]) {
			fields(row, "projectId")
		}
	}
}

func (opts shellWireOptions) encode(frame object, nested bool) object {
	if frame == nil || !opts.compact && !opts.ids {
		return frame
	}
	rows := frame
	if nested {
		switch frame["kind"] {
		case "snapshot":
			rows = asObject(frame["snapshot"])
		case "thread.updated", "project.updated":
			if !opts.compact {
				return frame
			}
			project := frame["kind"] == "project.updated"
			key := "thread"
			if project {
				key = "project"
			}
			frame[key] = shellRowWire(asObject(frame[key]), project)
			frame["compactShell"] = true
			return frame
		default:
			return frame
		}
	}
	if opts.compact {
		for _, key := range []string{"projects", "threads", "archivedThreads", "counts"} {
			if _, ok := rows[key]; !ok {
				continue
			}
			list := providerRows(rows[key])
			if len(list) == 0 {
				delete(rows, key)
				continue
			}
			if key != "counts" {
				for i, row := range list {
					list[i] = shellRowWire(row, key == "projects")
				}
				rows[key] = list
			}
		}
		frame["compactShell"] = true
	}
	if opts.ids {
		counts := map[string]int{}
		walkShellStrings(rows, func(v any) any {
			if s, ok := v.(string); ok && jsLength(s) >= 2 {
				counts[s]++
			}
			return v
		})
		var ids []string
		index := map[string]int{}
		walkShellStrings(rows, func(v any) any {
			s, ok := v.(string)
			if !ok || counts[s] < 2 {
				return v
			}
			i, ok := index[s]
			if !ok {
				i = len(ids)
				index[s] = i
				ids = append(ids, s)
			}
			return i
		})
		if len(ids) > 0 {
			frame["ids"] = ids
		}
	}
	return frame
}

var shellNullFields = strings.Fields("branch worktreePath forkedFrom activeProviderThreadId latestRunId latestRunRequestedAt latestRunStartedAt latestRunCompletedAt activeRunId activityRunStartedAt activityRunStatus lastError lastErrorClass lastErrorCode usageLimitResetAt pendingRuntimeRequest latestVisibleMessage latestUserMessageAt latestUserAuthoredMessageAt goal archivedAt settledOverride settledAt unsettledAt snoozedUntil snoozedAt limitRecovery pinnedAt autoSettleDisabledAt pinOrderKey lastVisitedAt opens titleRegeneration lastTitleRegeneration deletedAt")
var shellValueDefaults = object{"createdBy": "user", "creationSource": "web", "runtimeMode": "full-access", "interactionMode": "default", "latestRunStopRequested": false, "latestRunBackgroundWake": false, "blockedOnThreadWait": false, "status": "idle", "pendingGuestMessageCount": float64(0), "hasActionableProposedPlan": false, "itemCount": float64(0)}

// Keep baselines per subscription. A full row is always valid after eviction or a field removal.
type shellBaselines map[string]object

func (b shellBaselines) remember(row object) {
	if len(b) >= 2048 {
		clear(b)
	}
	b[rawString(row, "id")] = cloneManagedSettings(row)
}

func (b shellBaselines) delta(frame object) object {
	switch frame["kind"] {
	case "snapshot":
		if frame["resolvedRepositoryIdentityRoots"] == nil {
			clear(b)
			for _, row := range providerRows(asObject(frame["snapshot"])["threads"]) {
				b.remember(row)
			}
		}
	case "thread.removed":
		delete(b, rawString(frame, "threadId"))
	case "thread.updated":
		row := asObject(frame["thread"])
		id := rawString(row, "id")
		if frame["location"] != "active" {
			delete(b, id)
			return frame
		}
		previous := b[id]
		b.remember(row)
		if previous == nil {
			return frame
		}
		for k := range previous {
			if _, ok := row[k]; !ok {
				return frame
			}
		}
		patch := object{}
		for k, v := range row {
			if !reflect.DeepEqual(previous[k], v) {
				patch[k] = v
			}
		}
		if len(patch) > 12 {
			return frame
		}
		if len(patch) == 0 {
			return object{"kind": "cursor", "sequence": frame["sequence"]}
		}
		return object{"kind": "thread.patched", "sequence": frame["sequence"], "location": "active", "threadId": id, "patch": patch}
	}
	return frame
}
