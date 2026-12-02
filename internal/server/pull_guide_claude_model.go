package server

import (
	"slices"
	"strings"
)

func guideClaudeProfile(catalog manifestCatalog, model string, custom []any) (string, object, object) {
	var customAlias bool
	var customCaps object
	for _, value := range custom {
		name, _ := value.(string)
		row := asObject(value)
		if name == "" {
			name = str(row, "slug")
		}
		customAlias = customAlias || strings.EqualFold(name, model)
		if name == model {
			customCaps = asObject(claudeEffortToggle(row["capabilities"]))
		}
	}
	for _, entry := range catalog.Models {
		if entry.Slug != model && (customAlias || !slices.ContainsFunc(entry.Aliases, func(alias string) bool { return strings.EqualFold(alias, model) })) {
			continue
		}
		profile := catalog.Profiles[entry.Profile]
		return entry.Slug, asObject(claudeEffortToggle(profile["capabilities"])), asObject(asObject(profile["adapter"])["claudeCode"])
	}
	return model, customCaps, nil
}

func claudeGuideChoice(d object, selected string) string {
	fallback := str(d, "currentValue")
	options := providerRows(d["options"])
	for _, opt := range options {
		key := str(opt, "id")
		if selected == key && !slices.Contains(arrayField(d, "promptInjectedValues"), any(key)) {
			return key
		}
		if fallback == "" && opt["isDefault"] == true {
			fallback = key
		}
	}
	if selected != "" && len(options) == 0 {
		return selected
	}
	return fallback
}

func (s *Server) claudeGuideModelOptions(model, cfg, settings object) (string, string) {
	catalog, ok := s.manifest.current.Load().Providers["claudeAgent"]
	if !ok {
		catalog = bundledManifest.Providers["claudeAgent"]
	}
	slug, caps, adapter := guideClaudeProfile(catalog, str(model, "model"), arrayField(cfg, "customModels"))
	raw, _ := modelOption(model, "effort").(string)
	var effort string
	if caps == nil && slices.Contains([]string{"low", "medium", "high", "xhigh", "max"}, raw) {
		effort = raw
	}
	descriptors := providerRows(caps["optionDescriptors"])
	legacyUltra := raw == "ultracode" && slices.ContainsFunc(descriptors, func(d object) bool { return d["id"] == "ultracode" && d["type"] == "boolean" })
	for _, d := range descriptors {
		id := str(d, "id")
		value := modelOption(model, id)
		if d["type"] == "boolean" {
			b, chosen := value.(bool)
			if !chosen {
				if id == "thinking" {
					continue
				}
				b, chosen = d["currentValue"].(bool)
				if id == "ultracode" && legacyUltra {
					b, chosen = true, true
				}
			}
			if chosen {
				switch id {
				case "thinking":
					settings["alwaysThinkingEnabled"] = b
				case "ultracode":
					settings["ultracode"] = b
				case "fastMode":
					if b {
						settings["fastMode"] = true
					}
				}
			}
			continue
		}
		selected, _ := value.(string)
		if id == "effort" && legacyUltra {
			selected = "xhigh"
		}
		choice := claudeGuideChoice(d, strings.TrimSpace(selected))
		if id == "effort" {
			effort = choice
			if mapped, ok := asObject(adapter["effortMap"])[choice]; ok {
				effort, _ = mapped.(string)
			}
		}
		slug += str(asObject(asObject(adapter["modelSuffixes"])[id]), choice)
	}
	return slug, effort
}
