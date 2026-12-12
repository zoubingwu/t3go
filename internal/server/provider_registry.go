package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"os/exec"
	"slices"
	"strings"
	"time"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"
	"t3go/internal/codex"
)

//go:embed provider_catalog.json
var providerCatalogJSON []byte

var providerCatalog = func() map[string]object {
	var catalog map[string]object
	if err := json.Unmarshal(providerCatalogJSON, &catalog); err != nil {
		panic(err)
	}
	return catalog
}()

type providerRegistry struct {
	refresh      chan struct{}
	manifestDate string
	changed      chan struct{}
	signatures   map[string][32]byte
	byID         map[string]object
	ordered      []object
}

func providerRows(v any) []object {
	if rows, ok := v.([]object); ok {
		return rows
	}
	items, _ := v.([]any)
	rows := make([]object, 0, len(items))
	for _, item := range items {
		if row := asObject(item); row != nil {
			rows = append(rows, row)
		}
	}
	return rows
}

func sortProviderRows(rows []object) {
	order := []string{"codex", "claudeAgent", "opencode", "antigravity", "fx", "kiro"}
	rank := func(driver string) int {
		if n := slices.Index(order, driver); n >= 0 {
			return n
		}
		return len(order)
	}
	labels := collate.New(language.AmericanEnglish)
	slices.SortFunc(rows, func(a, b object) int {
		left, right := rawString(a, "driver"), rawString(b, "driver")
		return cmp.Or(cmp.Compare(rank(left), rank(right)), labels.CompareString(left, right), labels.CompareString(rawString(a, "displayName"), rawString(b, "displayName")), labels.CompareString(rawString(a, "instanceId"), rawString(b, "instanceId")))
	})
}

type providerSchedule struct {
	interval                   time.Duration
	performance, pauseLowPower bool
}

func (s *Server) providerSchedule() providerSchedule {
	settings, _ := s.settings()
	activity := asObject(settings["backgroundActivity"])
	config, values := backgroundSelectionFrom(activity).normalized()
	ms, _ := values["providerHealthRefreshInterval"].(float64)
	if legacy, ok := settings["providerHealthRefreshInterval"].(float64); ok && activity["profile"] == "balanced" {
		ms = legacy
	}
	return providerSchedule{
		interval:      time.Duration(ms) * time.Millisecond,
		performance:   config["profile"] == "performance",
		pauseLowPower: values["pauseWhenClientLowPower"] == true,
	}
}

func (s *Server) watchProviders(ctx context.Context) {
	defer s.jobs.Done()
	refresh := func(demand map[string]bool) {
		_, _ = s.refreshRegistry(ctx, nil, false, demand)
		if s.refreshManifest(ctx, time.Hour, false) {
			_, _ = s.refreshProviderRegistry(ctx, nil, false)
		}
	}
	refresh(nil)
	schedule := s.providerSchedule()
	var tick <-chan time.Time
	for {
		if tick == nil && schedule.interval > 0 {
			tick = time.After(schedule.interval)
		}
		select {
		case <-ctx.Done():
			return
		case <-s.providers.changed:
			refresh(nil)
			next := s.providerSchedule()
			if schedule.interval != next.interval {
				tick = nil
			}
			schedule = next
		case <-tick:
			tick = nil
			if demand := s.providerDemand(schedule.performance, schedule.pauseLowPower); len(demand) > 0 {
				refresh(demand)
			}
		}
	}
}

func providerEntries(settings object) object {
	entries := maps.Clone(asObject(settings["providerInstances"]))
	if entries == nil {
		entries = object{}
	}
	for driver := range providerCatalog {
		if _, ok := entries[driver]; !ok && driver != "acpRegistry" {
			entries[driver] = object{"driver": driver}
		}
	}
	return entries
}

func (s *Server) refreshProviderRegistry(ctx context.Context, input object, explicit bool) ([]object, error) {
	return s.refreshRegistry(ctx, input, explicit, nil)
}

func (s *Server) refreshRegistry(ctx context.Context, input object, explicit bool, demand map[string]bool) ([]object, error) {
	reg := &s.providers
	select {
	case reg.refresh <- struct{}{}:
		defer func() { <-reg.refresh }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	settings, err := s.runtimeSettings()
	if err != nil {
		return nil, err
	}
	id, cwd := rawString(input, "instanceId"), rawString(input, "cwd")
	cwdRequest := id != "" && cwd != ""
	manifest := s.manifest.current.Load()
	entries := providerEntries(settings)
	next := make(map[string]object, len(entries))
	sigs := make(map[string][32]byte, len(entries))
	type result struct {
		id  string
		row object
	}
	results := make(chan result, len(entries))
	var probed []string
	pending := 0
	for key, v := range entries {
		entry := asObject(v)
		selected := configuredProvider(settings, key)
		signature := sha256.Sum256([]byte(jsonValue([]any{manifest.UpdatedAt, entry, selected.enabled, selected.key, settings["enableProviderUpdateChecks"]})))
		sigs[key] = signature
		old := reg.byID[key]
		requested := explicit && !cwdRequest && (id == "" || id == key)
		periodic := selected.enabled && (demand[""] || demand[key])
		if old != nil && reg.signatures[key] == signature && !requested && !periodic {
			next[key] = old
			continue
		}
		pending++
		go func() {
			row := s.probeInstance(ctx, key, entry, selected, manifest)
			if row["installed"] == true && (settings["enableProviderUpdateChecks"] != false || input["updateCheck"] == true && id == key) {
				if install := s.providerInstallation(settings, key); install != nil {
					row["versionAdvisory"] = install.advisory(row, install.latest(ctx))
				}
			}
			if old != nil && old["driver"] == row["driver"] && old["enabled"] == row["enabled"] {
				if state := old["updateState"]; state != nil {
					row["updateState"] = state
				}
				previous, next := asObject(old["usageLimits"]), asObject(row["usageLimits"])
				if reg.signatures[key] == signature && previous != nil && previous["unavailable"] == nil && asObject(next["unavailable"])["reason"] == "probeFailed" {
					row["usageLimits"] = previous
				}
				if asObject(entry["config"])["setupMode"] != "managed" || row["driver"] != "codex" {
					row["models"] = mergeObservedModels(old, row)
				}
			}
			if old != nil && reg.signatures[key] == signature && old["workspaceSnapshots"] != nil {
				row["workspaceSnapshots"] = old["workspaceSnapshots"]
			}
			results <- result{key, row}
		}()
	}
	for range pending {
		out := <-results
		next[out.id] = out.row
		probed = append(probed, out.id)
	}
	if cwdRequest && next[id] != nil {
		s.scanProviderWorkspace(ctx, settings, next, id, cwd, input["fresh"] == true)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	rows := slices.Collect(maps.Values(next))
	if rows == nil {
		rows = []object{}
	}
	sortProviderRows(rows)
	changed := !sameProviderStatuses(reg.ordered, rows)
	if changed {
		for _, key := range probed {
			s.saveProviderStatus(key, next[key])
		}
	}
	s.mu.Lock()
	reg.byID, reg.ordered, reg.signatures, reg.manifestDate = next, rows, sigs, manifest.UpdatedAt
	s.mu.Unlock()
	if changed {
		s.publishConfig(object{"version": 1, "type": "providerStatuses", "payload": object{"providers": rows}})
	}
	return rows, nil
}

func (s *Server) providerIdentity(id string, entry object, sel selectionProvider) object {
	driver := rawString(entry, "driver")
	base := maps.Clone(providerCatalog[driver])
	if base == nil || !s.policy.driverAllowed(driver) {
		msg := fmt.Sprintf("Driver '%s' is not registered in this build.", driver)
		if !s.policy.driverAllowed(driver) {
			msg = rawString(s.policy.data, "organization") + "'s policy does not allow the " + cmp.Or(policyContract.Drivers[driver].Label, driver) + " provider."
		}
		row := object{"driver": driver, "instanceId": id, "displayName": cmp.Or(rawString(entry, "displayName"), driver), "enabled": false, "installed": false, "version": nil, "auth": object{"status": "unknown"}, "checkedAt": now(), "status": "disabled", "message": msg, "availability": "unavailable", "unavailableReason": msg, "models": []object{}, "skills": []object{}, "slashCommands": []object{}}
		if accent := rawString(entry, "accentColor"); accent != "" {
			row["accentColor"] = accent
		}
		return row
	}
	for _, key := range []string{"displayName", "accentColor"} {
		if text := rawString(entry, key); text != "" {
			base[key] = text
		}
	}
	group := driver + ":instance:" + id
	switch driver {
	case "codex":
		group = "codex:home:" + sel.key
	case "claudeAgent":
		group = "claude:home:" + sel.key
	}
	base["continuation"] = object{"groupKey": group}
	base["instanceId"], base["driver"], base["enabled"], base["installed"], base["version"], base["checkedAt"] = id, driver, sel.enabled, false, nil, now()
	base["skills"] = []object{}
	if driver == "antigravity" {
		base["workspaceSnapshots"] = []object{}
	}
	if driver == "fx" || driver == "kiro" {
		base["versionAdvisory"] = unknownVersion(base)
	}
	if driver == "opencode" {
		base["usageLimits"] = openCodeAccessStatus(entry, base)
	}
	label := policyContract.Drivers[driver].Label
	if !sel.enabled {
		base["status"], base["message"] = "disabled", label+" is disabled in T3 Code settings."
	} else {
		base["status"], base["message"] = "warning", label+" provider status has not been checked in this session yet."
	}
	return base
}

func (s *Server) probeInstance(ctx context.Context, id string, entry object, sel selectionProvider, manifest *providerManifest) object {
	base := s.providerIdentity(id, entry, sel)
	if base["availability"] == "unavailable" {
		return base
	}
	cfg := asObject(entry["config"])
	driver := rawString(base, "driver")
	if driver == "codex" && cfg["setupMode"] == "managed" {
		s.probeManagedCodex(ctx, id, cfg, base)
		if sel.enabled {
			s.applyProviderCatalog(base, nil, manifest)
		}
		return base
	}
	if !sel.enabled {
		s.applyProviderCatalog(base, cfg, manifest)
		return base
	}
	delete(base, "message")
	if driver == "codex" {
		validLimits := func(response object) bool {
			_, ok := decodeStoredShape(storageContracts.Roots["CodexRateLimitsResponse"], response, "")
			return ok
		}
		maps.Copy(base, codex.Discover(ctx, s.UpstreamVersion, cfg["setupMode"] == "managed", validLimits, func(ctx context.Context) (*exec.Cmd, error) { return s.codexCommand(ctx, id) }))
		if base["installed"] == false {
			binary := cmp.Or(rawString(cfg, "binaryPath"), "codex")
			if strings.Contains(rawString(base, "message"), "executable file not found") {
				msg := "Could not start Codex CLI (`" + binary + "`). Check Settings → Providers → Codex → Binary path on the server."
				if binary == "codex" {
					msg += " Installing ChatGPT or Codex desktop may not add codex to PATH."
				} else {
					msg += " Make sure the configured executable exists and is executable."
				}
				base["message"] = msg
			}

		}
	} else if driver == "kiro" {
		s.probeKiro(ctx, entry, base)
	} else if driver == "muse" {
		s.probeMuse(ctx, entry, base)
	} else if driver == "pi" {
		s.probePi(ctx, entry, base)
	} else if driver == "antigravity" {
		s.probeAntigravity(ctx, id, entry, base)
	} else if driver == "fx" {
		s.probeFx(ctx, entry, base)
	} else if driver == "acpRegistry" && cfg["source"] != "local" && rawString(cfg, "agentId") != "" {
		s.probeRegistry(ctx, entry, base)
	} else if driver == "acpRegistry" && cfg["source"] == "local" && strings.TrimSpace(rawString(cfg, "commandPath")) != "" {
		s.probeLocalACP(ctx, driver, entry, base)
	} else if driver == "opencode" {
		s.probeOpenCode(ctx, id, entry, base)
	} else {
		probeOtherInstance(ctx, base, cfg)
	}
	s.applyProviderCatalog(base, cfg, manifest)
	return base
}

func (s *Server) applyProviderCatalog(base, cfg object, manifest *providerManifest) {
	driver := rawString(base, "driver")
	if providerCatalog[driver] == nil {
		return
	}
	if base["installed"] == true && base["enabled"] == true {
		if advisory := manifest.advisory(driver, rawString(base, "version"), s.UpstreamVersion); advisory != nil {
			base["compatibilityAdvisory"] = advisory
		}
	}
	if driver == "claudeAgent" {
		base["models"] = manifest.claudeModels()
	}
	base["models"] = configuredCatalogModels(providerRows(base["models"]), arrayField(cfg, "customModels"))
	if driver == "codex" {
		applyCodexCatalog(base, manifest.Providers["codex"])
	}
}

func unknownVersion(row object) object {
	return object{"status": "unknown", "currentVersion": row["version"], "latestVersion": nil, "updateCommand": nil, "canUpdate": false, "canInstallVersion": false, "checkedAt": row["checkedAt"], "message": nil}
}
func unsupportedUsage(row object) object {
	return object{"checkedAt": row["checkedAt"], "windows": []object{}, "unavailable": object{"reason": "unsupported"}}
}

func configuredCatalogModels(models []object, custom []any) []object {
	if len(custom) == 0 {
		return models
	}
	out := slices.Clone(models)
	bySlug := map[string]int{}
	var fallback any
	for i, m := range out {
		bySlug[rawString(m, "slug")] = i
		if fallback == nil {
			fallback = m["capabilities"]
		}
	}
	for _, item := range custom {
		entry := asObject(item)
		slug, _ := item.(string)
		slug = strings.TrimSpace(cmp.Or(slug, rawString(entry, "slug")))
		if slug == "" {
			continue
		}
		name := cmp.Or(strings.TrimSpace(rawString(entry, "name")), slug)
		if i, ok := bySlug[slug]; ok {
			if name != slug {
				out[i] = maps.Clone(out[i])
				out[i]["name"] = name
				delete(out[i], "shortName")
			}
			continue
		}
		caps := entry["capabilities"]
		if caps == nil {
			caps = fallback
		}
		bySlug[slug] = len(out)
		out = append(out, object{"slug": slug, "name": name, "isCustom": true, "capabilities": caps})
	}
	return out
}
