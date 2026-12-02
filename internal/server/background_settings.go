package server

import (
	"cmp"
	"maps"
	"reflect"
)

// All intervals use the milliseconds carried by the settings API.
func backgroundPreset(profile string) object {
	p := object{
		"automaticGitFetchInterval": 30_000.0, "providerHealthRefreshInterval": 300_000.0,
		"hostPowerMonitorActiveInterval": 30_000.0, "hostPowerMonitorIdleInterval": 300_000.0,
		"pauseWhenHostLocked": true, "pauseWhenHostLowPower": true,
		"pauseWhenClientLowPower": true, "pauseWhenOnBattery": false,
	}
	switch profile {
	case "performance":
		p["automaticGitFetchInterval"] = 15_000.0
		p["providerHealthRefreshInterval"] = 60_000.0
		p["hostPowerMonitorIdleInterval"] = 120_000.0
		p["pauseWhenHostLowPower"] = false
		p["pauseWhenClientLowPower"] = false
	case "battery-saver":
		p["automaticGitFetchInterval"] = 0.0
		p["providerHealthRefreshInterval"] = 900_000.0
		p["hostPowerMonitorActiveInterval"] = 60_000.0
		p["hostPowerMonitorIdleInterval"] = 600_000.0
		p["pauseWhenOnBattery"] = true
	}
	return p
}

type backgroundSelection struct {
	base      string
	overrides object
}

func (b backgroundSelection) normalized() (object, object) {
	preset := backgroundPreset(b.base)
	values := maps.Clone(preset)
	for key, value := range b.overrides {
		if _, known := preset[key]; known {
			values[key] = value
		}
	}
	for _, name := range []string{b.base, "balanced", "performance", "battery-saver"} {
		if reflect.DeepEqual(values, backgroundPreset(name)) {
			return object{"schemaVersion": float64(1), "profile": name, "overrides": object{}}, values
		}
	}
	sparse := object{}
	for k, v := range values {
		if v != preset[k] {
			sparse[k] = v
		}
	}
	return object{"schemaVersion": float64(1), "profile": "custom", "baseProfile": b.base, "overrides": sparse}, values
}

func backgroundSelectionFrom(s object) backgroundSelection {
	mode := cmp.Or(rawString(s, "profile"), "balanced")
	if mode == "custom" {
		return backgroundSelection{cmp.Or(rawString(s, "baseProfile"), "balanced"), asObject(s["overrides"])}
	}
	return backgroundSelection{mode, nil}
}

var legacyBackgroundIntervals = []string{"automaticGitFetchInterval", "providerHealthRefreshInterval"}

func applyBackgroundSettings(raw, patch, standard object) {
	b := asObject(raw["backgroundActivity"])
	current := backgroundSelectionFrom(b)
	if current.base == "balanced" && (b == nil || (b["profile"] == "balanced" && b["baseProfile"] == nil && len(asObject(b["overrides"])) == 0)) {
		current.base = cmp.Or(rawString(raw, "backgroundActivityProfile"), "balanced")
		current.overrides = object{}
		for _, k := range legacyBackgroundIntervals {
			v, found := raw[k]
			if !found {
				v = standard[k]
			}
			current.overrides[k] = v
		}
	}
	canonical, _ := current.normalized()
	if p := asObject(patch["backgroundActivity"]); p != nil {
		maps.Copy(canonical, p)
		current = backgroundSelectionFrom(canonical)
	} else {
		current = backgroundSelectionFrom(canonical)
		if mode := rawString(patch, "backgroundActivityProfile"); mode != "" {
			current = backgroundSelection{base: mode}
		}
		overrides := maps.Clone(current.overrides)
		if overrides == nil {
			overrides = object{}
		}
		for _, k := range legacyBackgroundIntervals {
			if v, ok := patch[k]; ok {
				overrides[k] = v
			}
		}
		current.overrides = overrides
	}
	config, values := current.normalized()
	resolved := object{"backgroundActivity": config, "backgroundActivityProfile": backgroundSelectionFrom(config).base}
	for _, k := range legacyBackgroundIntervals {
		resolved[k] = values[k]
	}
	for k, v := range resolved {
		if reflect.DeepEqual(v, standard[k]) {
			delete(raw, k)
		} else {
			raw[k] = v
		}
	}
}

func decodePreferencePatch(patch object) error {
	shape := storageContracts.Nodes[storageContracts.Roots["EnvironmentPreferencesPatch"]]
	for _, key := range shape.Order {
		value, present := patch[key]
		if !present {
			continue
		}
		field := shape.Fields[key]
		v, ok := decodeStoredShape(field, value, key)
		if !ok {
			return settingShapeError(field, value, settingPath(`["patch"]`, key))
		}
		patch[key] = v
	}
	return nil
}
