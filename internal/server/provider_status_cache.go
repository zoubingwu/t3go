package server

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
)

func (s *Server) providerCachePath(id string) string {
	if !filepath.IsLocal(id) || filepath.Base(id) != id {
		return ""
	}
	return filepath.Join(s.Base, "caches", id+".json")
}

func (s *Server) readProviderStatus(id, driver string) object {
	data, err := os.ReadFile(s.providerCachePath(id))
	if err != nil {
		return nil
	}
	var row object
	if json.Unmarshal(data, &row) != nil || row["instanceId"] != id || row["driver"] != driver || row["enabled"] != true {
		return nil
	}
	found, ok := decodeStoredShape(storageContracts.Roots["ServerProvider"], row, "")
	if !ok {
		return nil
	}
	return asObject(found)
}

// Publish the boot snapshot before the first health check can wait on a provider process.
func (s *Server) seedProviderSnapshots() {
	settings, err := s.runtimeSettings()
	if err != nil {
		return
	}
	manifest := s.manifest.current.Load()
	byID := map[string]object{}
	for id, v := range providerEntries(settings) {
		entry := asObject(v)
		selected := configuredProvider(settings, id)
		row := s.providerIdentity(id, entry, selected)
		if row["availability"] == "unavailable" {
			byID[id] = row
			continue
		}
		driver := rawString(row, "driver")
		s.applyProviderCatalog(row, asObject(entry["config"]), manifest)
		if selected.enabled {
			if cached := s.readProviderStatus(id, driver); cached != nil {
				row["models"] = hydrateModels(providerRows(row["models"]), providerRows(cached["models"]))
				delete(row, "message")
				for _, key := range []string{"installed", "version", "status", "auth", "checkedAt", "slashCommands", "skills", "message"} {
					if value, ok := cached[key]; ok {
						row[key] = value
					}
				}
				if row["installed"] == true {
					if a := manifest.advisory(driver, rawString(row, "version"), s.UpstreamVersion); a != nil {
						row["compatibilityAdvisory"] = a
					}
				}
			} else if driver != "codex" && driver != "claudeAgent" && driver != "opencode" {
				continue
			}
		}
		byID[id] = row
	}
	ordered := slices.Collect(maps.Values(byID))
	sortProviderRows(ordered)
	s.mu.Lock()
	s.providers.byID, s.providers.ordered, s.providers.manifestDate = byID, ordered, manifest.UpdatedAt
	s.mu.Unlock()
}

func hydrateModels(fallback, cached []object) []object {
	seen := make(map[string]bool, len(fallback))
	for _, m := range fallback {
		seen[rawString(m, "slug")] = true
	}
	out := slices.Clone(fallback)
	for _, m := range cached {
		if !seen[rawString(m, "slug")] && m["isCustom"] != true {
			out = append(out, m)
		}
	}
	return out
}

func (s *Server) saveProviderStatus(id string, row object) {
	path := s.providerCachePath(id)
	if path == "" {
		return
	}
	v := maps.Clone(row)
	for _, field := range []string{"workspaceSnapshots", "workspaceRescannedAt", "updateState"} {
		delete(v, field)
	}
	if b, err := json.MarshalIndent(v, "", "  "); err == nil && os.MkdirAll(filepath.Dir(path), 0700) == nil {
		_ = writeConfigFileAtomically(path, append(b, '\n'))
	}
}

func retainMissingModels(row object) bool {
	driver, status := rawString(row, "driver"), rawString(row, "status")
	installed := row["installed"] == true
	auth := rawString(asObject(row["auth"]), "status")
	switch driver {
	case "kiro":
		return true
	case "claudeAgent":
		return status != "ready" || row["modelsIncomplete"] == true
	case "acpRegistry":
		return !(installed && status == "ready" && row["nativeSessions"] != nil)
	case "pi":
		return !(installed && (status == "ready" || status == "warning") && auth != "unknown")
	case "codex", "antigravity", "opencode":
	default:
		return !installed || status != "ready"
	}
	if driver != "opencode" && (row["enabled"] != true || auth == "unauthenticated") {
		return false
	}
	switch status {
	case "error":
		return installed
	case "warning":
		if !installed {
			return row["enabled"] == true
		}
		return driver != "antigravity" || auth == "unknown"
	default:
		return false
	}
}

func mergeObservedModels(previous, next object) []object {
	before := providerRows(previous["models"])
	models := slices.Clone(providerRows(next["models"]))
	old := map[string]object{}
	for _, m := range before {
		old[rawString(m, "slug")] = m
	}
	preserveDefault := !slices.ContainsFunc(models, func(m object) bool { return m["isDefault"] == true })
	seen := map[string]bool{}
	for i, m := range models {
		slug := rawString(m, "slug")
		seen[slug] = true
		p := old[slug]
		if p == nil {
			continue
		}
		hasOptions := func(v object) bool { return len(providerRows(asObject(v["capabilities"])["optionDescriptors"])) > 0 }
		if !hasOptions(m) && hasOptions(p) {
			m = maps.Clone(m)
			m["capabilities"] = p["capabilities"]
		}
		if preserveDefault && p["isDefault"] == true {
			m = maps.Clone(m)
			m["isDefault"] = true
			var aliases []string
			for _, row := range []object{m, p} {
				switch a := row["aliases"].(type) {
				case []string:
					for _, v := range a {
						if !slices.Contains(aliases, v) {
							aliases = append(aliases, v)
						}
					}
				case []any:
					for _, v := range a {
						if name, ok := v.(string); ok && !slices.Contains(aliases, name) {
							aliases = append(aliases, name)
						}
					}
				}
			}
			if len(aliases) > 0 {
				m["aliases"] = aliases
			}
		}
		models[i] = m
	}
	if !retainMissingModels(next) {
		return models
	}
	for _, row := range providerRows(next["updateRequiredModels"]) {
		seen[rawString(row, "slug")] = true
	}
	unavailable := map[string]bool{}
	for _, row := range providerRows(next["subProviders"]) {
		if _, ok := row["unavailableReason"]; ok {
			unavailable[rawString(row, "name")] = true
		}
	}
	for _, m := range before {
		if !seen[rawString(m, "slug")] && m["isCustom"] != true && !unavailable[rawString(m, "subProvider")] {
			models = append(models, m)
		}
	}
	return models
}
