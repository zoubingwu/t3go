package server

import (
	"maps"
	"slices"
)

func (m *providerManifest) claudeModels() []object {
	catalog, ok := m.Providers["claudeAgent"]
	if !ok {
		catalog = bundledManifest.Providers["claudeAgent"]
	}
	rows := make([]object, 0, len(catalog.Models))
	for _, entry := range catalog.Models {
		caps := catalog.Profiles[entry.Profile]["capabilities"]
		model := object{"slug": entry.Slug, "name": entry.Name, "isCustom": false, "capabilities": claudeEffortToggle(caps)}
		if entry.ShortName != "" {
			model["shortName"] = entry.ShortName
		}
		if entry.SubProvider != "" {
			model["subProvider"] = entry.SubProvider
		}
		if entry.Aliases != nil {
			model["aliases"] = entry.Aliases
		}
		if entry.Slug == catalog.Defaults.Chat {
			model["isDefault"] = true
		}
		if entry.Status == "legacy" {
			model["isLegacy"] = true
		}
		if entry.isNew() {
			model["badge"] = "new"
		}
		rows = append(rows, model)
	}
	return rows
}

func claudeEffortToggle(caps any) any {
	descriptors := providerRows(asObject(caps)["optionDescriptors"])
	for i, d := range descriptors {
		if d["id"] != "effort" || d["type"] != "select" {
			continue
		}
		options := providerRows(d["options"])
		hasXhigh, hasUltra := false, false
		selected := rawString(d, "currentValue")
		for _, o := range options {
			hasXhigh = hasXhigh || o["id"] == "xhigh"
			hasUltra = hasUltra || o["id"] == "ultracode"
			if selected == "" && o["isDefault"] == true {
				selected = rawString(o, "id")
			}
		}
		if !hasUltra {
			continue
		}
		next := make([]object, 0, len(options))
		for _, o := range options {
			if o["id"] == "ultracode" {
				if hasXhigh {
					continue
				}
				replacement := object{"id": "xhigh", "label": "Extra High"}
				if o["isDefault"] == true {
					replacement["isDefault"] = true
				}
				o = replacement
			} else if selected == "ultracode" {
				o = maps.Clone(o)
				delete(o, "isDefault")
				if o["id"] == "xhigh" {
					o["isDefault"] = true
				}
			}
			next = append(next, o)
		}
		effort := maps.Clone(d)
		effort["options"] = next
		if effort["currentValue"] == "ultracode" {
			effort["currentValue"] = "xhigh"
		}
		toggle := object{"id": "ultracode", "label": "Ultracode", "type": "boolean"}
		if selected == "ultracode" {
			toggle["currentValue"] = true
		}
		return object{"optionDescriptors": slices.Replace(slices.Clone(descriptors), i, i+1, effort, toggle)}
	}
	return caps
}
