package server

import (
	"fmt"
	"maps"
	"net/url"
	"slices"
)

func patchUsageLimits(raw object, value any) error {
	const key = "usageLimitSources"
	patch := asObject(value)
	if patch == nil {
		return fmt.Errorf("Expected object\n  at [\"patch\"][\"usageLimitSources\"]")
	}
	entries := maps.Clone(asObject(raw[key]))
	if entries == nil {
		entries = object{}
	}
	id := *storageContracts.Nodes[serverSettingField(key)].Index
	for _, name := range slices.Sorted(maps.Keys(patch)) {
		value := patch[name]
		if value == nil {
			delete(entries, name)
			continue
		}
		path := settingPath(`["patch"]["usageLimitSources"]`, name)
		decoded, ok := decodeStoredShape(id, value, "")
		if !ok {
			return settingShapeError(id, value, path)
		}
		cfg := asObject(decoded)
		u, err := url.Parse(rawString(cfg, "url"))
		if err != nil || u.Hostname() == "" || u.Scheme != "http" && u.Scheme != "https" || u.User != nil {
			return fmt.Errorf("Expected an HTTP(S) URL\n  at %s", settingPath(path, "url"))
		}
		entries[name] = cfg
	}
	setSparseMap(raw, key, entries)
	return nil
}

func mapUsageLimitKeys(entries object, visit func(string, any) any) object {
	out := maps.Clone(entries)
	for id, value := range entries {
		cfg := maps.Clone(asObject(value))
		if key, ok := cfg["managementKey"]; ok {
			cfg["managementKey"] = visit("usage-limit-source-"+slotPart(id), key)
		}
		out[id] = cfg
	}
	return out
}
