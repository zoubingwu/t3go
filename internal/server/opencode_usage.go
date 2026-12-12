package server

import (
	"cmp"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

const workspaceUsageError = "OpenCode could not read workspace usage."

func openCodeAccessStatus(entry, row object) object {
	if entry["usageAccess"] == "allowed" {
		return unsupportedUsage(row)
	}
	return object{"checkedAt": row["checkedAt"], "windows": []object{}, "needsUsageAccess": true}
}

func openCodeUsageFailure(row object, message string) object {
	return object{"checkedAt": row["checkedAt"], "windows": []object{}, "unavailable": object{"reason": "probeFailed", "message": message}}
}

type openCodeMeter struct {
	Percent  *float64
	Limited  bool
	ResetsAt json.RawMessage
}

func openCodeWindows(meters map[string]openCodeMeter) []object {
	windows := []object{}
	for _, spec := range []struct {
		key, kind, label string
		minutes          int
	}{
		{"rolling", "session", "Session", 300},
		{"weekly", "weekly", "Weekly", 10080},
		{"monthly", "monthly", "Monthly", 0},
	} {
		meter := meters[spec.key]
		if meter.Percent == nil {
			return nil
		}
		var reset time.Time
		if err := json.Unmarshal(meter.ResetsAt, &reset); err != nil {
			var ms int64
			if json.Unmarshal(meter.ResetsAt, &ms) != nil {
				return nil
			}
			reset = time.UnixMilli(ms)
		}
		if reset.IsZero() {
			return nil
		}
		used := min(100, max(0, *meter.Percent))
		if meter.Limited {
			used = 100
		}
		w := object{"id": "go_" + spec.key, "kind": spec.kind, "label": "Go · " + spec.label, "usedPercent": used, "resetsAt": iso(reset)}
		if spec.minutes > 0 {
			w["windowDurationMins"] = spec.minutes
		}
		windows = append(windows, w)
	}
	return windows
}

type openCodeWorkspaceUsage struct {
	Workspace struct{ ID, Name, UsageURL string }
	Go        map[string]openCodeMeter
	Budgets   []openCodeBudget
}

type openCodeBudget struct {
	ID, Scope, Per, Coverage string
	Limit, Spent             float64
	Shared                   bool
	ResetsAt                 int64
	Models                   []struct {
		ProviderID, ModelID, Name string
		Spent                     *float64
	}
}

func (b openCodeBudget) windows(providers []string) []object {
	scope := "Individual"
	if b.Shared || b.Scope == "combined" {
		scope = "Shared"
	}
	window := func(id, label string, spent float64) object {
		percent := 100.0
		if b.Limit > 0 {
			percent = min(100, max(0, spent/b.Limit*100))
		}
		return object{"id": "budget_" + id, "kind": "other", "label": "Console · " + scope + " · " + label, "usedPercent": percent, "resetsAt": iso(time.UnixMilli(b.ResetsAt))}
	}
	names, ids := []string{}, []string{}
	individual := []object{}
	for _, model := range b.Models {
		id := model.ProviderID + "/" + model.ModelID
		ids = append(ids, id)
		names = append(names, model.Name)
		if model.Spent != nil && b.Per == "model" && b.Coverage == "models" {
			w := window(b.ID+"_"+model.ProviderID+"_"+model.ModelID, model.Name, *model.Spent)
			w["modelIds"] = []string{id}
			individual = append(individual, w)
		}
	}
	if len(individual) > 0 && len(individual) == len(b.Models) {
		return individual
	}
	label := "All spend"
	if b.Coverage == "models" {
		label = cmp.Or(strings.Join(names, ", "), "Models")
	}
	if b.Per == "model" {
		label += " · Most used model"
	}
	w := window(b.ID, label, b.Spent)
	switch {
	case b.Per == "model":
		w["modelIds"] = []string{}
	case b.Coverage == "models":
		w["modelIds"] = ids
	default:
		w["providerIds"] = providers
	}
	return []object{w}
}

func (s openCodeServer) workspaceUsage(ctx context.Context, query string, entry, row object) object {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	res, err := s.sendRequest(ctx, http.MethodGet, "/api/experimental/usage/limits"+query, nil)
	if err != nil {
		return openCodeUsageFailure(row, workspaceUsageError)
	}
	defer res.Body.Close()
	if res.StatusCode == 404 || res.StatusCode == 405 || res.StatusCode == 200 && strings.HasPrefix(res.Header.Get("Content-Type"), "text/html") {
		return openCodeLocalUsage(ctx, entry, row)
	}
	decoder := json.NewDecoder(io.LimitReader(res.Body, 4<<20))
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		var problem struct{ Message string }
		_ = decoder.Decode(&problem)
		return openCodeUsageFailure(row, cmp.Or(strings.TrimSpace(problem.Message), workspaceUsageError))
	}
	var page struct {
		Location *struct{ Directory *string }
		Data     json.RawMessage
	}
	var data *openCodeWorkspaceUsage
	if decoder.Decode(&page) != nil || page.Location == nil || page.Location.Directory == nil || json.Unmarshal(page.Data, &data) != nil {
		return openCodeUsageFailure(row, workspaceUsageError)
	}
	if data == nil {
		return openCodeLocalUsage(ctx, entry, row)
	}
	return s.renderWorkspaceUsage(ctx, query, entry, row, data)
}

func (s openCodeServer) renderWorkspaceUsage(ctx context.Context, query string, entry, row object, data *openCodeWorkspaceUsage) object {
	if data.Budgets == nil || data.Workspace.ID == "" {
		return openCodeUsageFailure(row, workspaceUsageError)
	}
	windows := []object{}
	if data.Go != nil {
		windows = openCodeWindows(data.Go)
		if windows == nil {
			return openCodeUsageFailure(row, workspaceUsageError)
		}
	}
	var providers []string
	if slices.ContainsFunc(data.Budgets, func(b openCodeBudget) bool { return b.Per == "set" && b.Coverage == "all" }) {
		providers = s.consoleProviderIDs(ctx, query)
	}
	var budgets []object
	for _, b := range data.Budgets {
		budgets = append(budgets, b.windows(providers)...)
	}
	slices.SortFunc(budgets, func(a, b object) int { return strings.Compare(rawString(a, "id"), rawString(b, "id")) })
	windows = append(windows, budgets...)
	workspace := data.Workspace
	limits := object{"checkedAt": row["checkedAt"], "windows": windows, "credentialFingerprint": "workspace:" + workspace.ID}
	if len(windows) == 0 {
		limits = openCodeLocalUsage(ctx, entry, row)
		if asObject(limits["unavailable"])["reason"] != "unsupported" {
			return limits
		}
	}
	if u, err := url.Parse(workspace.UsageURL); err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" {
		limits["externalUsage"] = object{"label": cmp.Or(strings.TrimSpace(workspace.Name), workspace.ID), "url": u.String()}
	}
	return limits
}

func (s openCodeServer) consoleProviderIDs(ctx context.Context, query string) []string {
	providers := []string{}
	var list struct {
		Data []struct{ ID, IntegrationID string }
	}
	if s.get(ctx, "/api/provider"+query, &list) != nil {
		return providers
	}
	for _, p := range list.Data {
		if p.IntegrationID == "opencode" && p.ID != "opencode-go" {
			providers = append(providers, p.ID)
		}
	}
	return providers
}
