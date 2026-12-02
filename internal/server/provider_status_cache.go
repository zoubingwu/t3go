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
	if driver != "codex" && driver != "antigravity" && driver != "opencode" {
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
