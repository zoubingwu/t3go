package server

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"unicode"
)

func delegationModelOptions(model object) []any {
	options := []any{}
	for _, d := range providerRows(asObject(model["capabilities"])["optionDescriptors"]) {
		values := []any{}
		if d["type"] == "boolean" {
			values = []any{false, true}
		} else {
			for _, v := range providerRows(d["options"]) {
				values = append(values, v["id"])
			}
		}
		o := object{"id": d["id"], "values": values}
		if v := d["currentValue"]; v != nil {
			o["default"] = v
		} else if choice := recordWithField(providerRows(d["options"]), "isDefault", true); choice != nil {
			o["default"] = choice["id"]
		}
		options = append(options, o)
	}
	return options
}

func capabilityModels(provider object, models []object, inherited, settings object, search string) ([]any, int) {
	pref := asObject(asObject(settings["providerModelPreferences"])[rawString(provider, "instanceId")])
	hidden, order := arrayField(pref, "hiddenModels"), arrayField(pref, "modelOrder")
	visible := slices.DeleteFunc(slices.Clone(models), func(m object) bool { return m["isCustom"] != true && slices.Contains(hidden, m["slug"]) })
	rank := func(slug any) int {
		i := slices.Index(order, slug)
		if i < 0 {
			return len(order)
		}
		return i
	}
	slices.SortStableFunc(visible, func(a, b object) int { return cmp.Compare(rank(a["slug"]), rank(b["slug"])) })
	text := strings.ToLower(strings.Join([]string{rawString(provider, "instanceId"), rawString(provider, "driver"), rawString(provider, "displayName")}, " "))
	words := append(strings.Fields(text), strings.FieldsFunc(text, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) })...)
	modelText := func(m object) string {
		return strings.ToLower(rawString(m, "slug") + " " + rawString(m, "name") + " " + rawString(m, "subProvider"))
	}
	terms := slices.DeleteFunc(strings.Fields(strings.ToLower(search)), func(t string) bool {
		return slices.Contains(words, t) || strings.Contains(text, t) && !slices.ContainsFunc(visible, func(m object) bool { return strings.Contains(modelText(m), t) })
	})
	full := slices.Contains([]string{"codex", "claudeAgent", "muse", "grok"}, rawString(provider, "driver"))
	out := []any{}
	eligible, current := 0, 0
	for _, m := range visible {
		if slices.ContainsFunc(terms, func(term string) bool { return !strings.Contains(modelText(m), term) }) {
			continue
		}
		eligible++
		if len(terms) > 0 {
			if len(out) >= 8 {
				continue
			}
		} else {
			show := m["isLegacy"] != true && (full || current < 8)
			if m["isLegacy"] != true {
				current++
			}
			pin := m["isCustom"] == true || inherited["instanceId"] == provider["instanceId"] && inherited["model"] == m["slug"] || slices.ContainsFunc(providerRows(settings["favorites"]), func(f object) bool { return f["provider"] == provider["instanceId"] && f["model"] == m["slug"] })
			if !show && !pin {
				continue
			}
		}
		row := object{"id": m["slug"]}
		if !strings.EqualFold(rawString(m, "slug"), rawString(m, "name")) {
			row["label"] = m["name"]
		}
		if opts := delegationModelOptions(m); len(opts) > 0 {
			row["options"] = opts
		}
		out = append(out, row)
	}
	return out, eligible - len(out)
}

func (s *Server) delegationCapabilities(ctx context.Context, parent object, limits queueCaller, args object) object {
	rows, err := s.refreshProviderRegistry(ctx, nil, false)
	if err != nil {
		return mcpQueueError(err)
	}
	settings, err := s.runtimeSettings()
	if err != nil {
		return mcpQueueError(err)
	}
	inherited := asObject(parent["modelSelection"])
	options := []any{}
	providers := []any{}
	cwd := ""
	if parent != nil {
		p, err := projectFrom(s.exportReaders, rawString(parent, "projectId"))
		if err != nil {
			return mcpQueueError(err)
		}
		cwd = cmp.Or(rawString(parent, "worktreePath"), rawString(p, "workspaceRoot"))
	}
	for _, p := range rows {
		id := rawString(p, "instanceId")
		models := providerRows(p["models"])
		if cwd != "" && p["enabled"] == true {
			snap := recordWithField(providerRows(p["workspaceSnapshots"]), "cwd", cwd)
			if snap == nil {
				fresh, err := s.refreshProviderRegistry(ctx, object{"instanceId": id, "cwd": cwd}, true)
				if err != nil {
					return mcpQueueError(err)
				}
				snapshotProvider := recordWithField(fresh, "instanceId", id)
				snap = recordWithField(providerRows(snapshotProvider["workspaceSnapshots"]), "cwd", cwd)
			}
			if snap["models"] != nil {
				models = providerRows(snap["models"])
			}
		}
		if inherited["instanceId"] == id {
			available := asObject(recordWithField(models, "slug", inherited["model"])["capabilities"])["optionDescriptors"]
			descriptors := providerRows(available)
			for _, o := range providerRows(inherited["options"]) {
				if available == nil || recordWithField(descriptors, "id", o["id"]) != nil {
					options = append(options, o)
				}
			}
		}
		constraints := []any{}
		if p["availability"] == "unavailable" {
			constraints = append(constraints, cmp.Or(rawString(p, "unavailableReason"), "Provider driver is unavailable."))
		}
		if p["enabled"] != true || parent != nil && !projectProviderEnabled(settings, rawString(parent, "projectId"), id) {
			constraints = append(constraints, "Provider instance is disabled.")
		} else {
			if p["installed"] != true {
				constraints = append(constraints, "Provider executable is not installed.")
			}
			if p["status"] == "error" || p["status"] == "disabled" {
				constraints = append(constraints, cmp.Or(rawString(p, "message"), "Provider status is "+rawString(p, "status")+"."))
			}
			if asObject(p["auth"])["status"] == "unauthenticated" {
				constraints = append(constraints, "Provider is not authenticated.")
			}
		}
		listed, omitted := capabilityModels(p, models, inherited, settings, rawString(args, "search"))
		row := object{
			"providerInstanceId": id, "driverKind": p["driver"], "displayName": p["displayName"], "models": listed,
			"constraints": constraints, "canRunChildTask": len(constraints) == 0,
			"canRunCrossProviderChildTask": len(constraints) == 0,
		}
		if modes := p["supportedRuntimeModes"]; modes != nil {
			row["runtimeModes"] = modes
			if vals, ok := modes.([]string); ok {
				out := make([]any, len(vals))
				for i, v := range vals {
					out[i] = v
				}
				row["runtimeModes"] = out
			}
		}
		if omitted > 0 {
			row["omittedModels"] = omitted
		}
		providers = append(providers, row)
	}
	return delegationResult("orchestrator_capabilities", object{"parentThreadId": parent["id"], "inheritedProviderInstanceId": inherited["instanceId"], "inheritedModel": inherited["model"], "inheritedOptions": options, "runtimeMode": limits.mode, "interactionMode": limits.interaction, "providers": providers, "features": object{"appOwnedSubagents": true, "asyncPolling": true, "cancellation": true, "batchThreadCreation": true, "threadManagement": true, "incrementalThreadRead": true, "scheduledTasks": true, "maxBatchThreads": 20}})
}
