package server

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"
)

func (d *policyDocument) managedSettings() []policySetting {
	if d == nil {
		return nil
	}
	entries := make([]policySetting, 0, len(d.settings))
	for _, f := range d.settings {
		row := asObject(asObject(d.data["settings"])[f.name])
		entries = append(entries, policySetting{path: f.name, parts: strings.Split(f.name, "."), value: row["value"], locked: row["locked"] == true})
	}
	return entries
}

func managedFill(current, defaults any) any {
	fields := asObject(current)
	seed := asObject(defaults)
	if fields == nil || seed == nil {
		return current
	}
	result := maps.Clone(fields)
	for name, fallback := range seed {
		if value, present := result[name]; present {
			result[name] = managedFill(value, fallback)
		} else {
			result[name] = cloneManagedValue(fallback)
		}
	}
	return result
}

func (d *policyDocument) fillManagedDefaults(raw object) object {
	for _, entry := range d.managedSettings() {
		if entry.locked || entry.path == "idleCompaction" && raw["compactIdleThreads"] != nil && raw["idleCompaction"] == nil {
			continue
		}
		if present, ok := policyGet(raw, entry.parts); ok {
			raw = policySet(raw, entry.parts, managedFill(present, entry.value))
		} else {
			raw = policySet(raw, entry.parts, cloneManagedValue(entry.value))
		}
	}
	return raw
}

func (d *policyDocument) settingsWriteDefaults() (object, error) {
	var spec object
	if err := json.Unmarshal(defaults, &spec); err != nil {
		return nil, err
	}
	for _, entry := range d.managedSettings() {
		if !entry.locked {
			spec = policySet(spec, entry.parts, cloneManagedValue(entry.value))
		}
	}
	return spec, nil
}

func managedTargets(raw object, entry policySetting) [][]string {
	out := [][]string{entry.parts}
	if _, projectKey := projectSettingFields()[entry.parts[0]]; projectKey {
		for _, id := range slices.Sorted(maps.Keys(asObject(raw[projectOverrides]))) {
			target := append([]string{projectOverrides, id}, entry.parts...)
			if _, exists := policyGet(raw, target[:3]); exists {
				out = append(out, target)
			}
		}
	}
	return out
}

func (d *policyDocument) applyManagedSettings(raw object) object {
	result := d.fillManagedDefaults(raw)
	background := object{}
	for _, entry := range d.managedSettings() {
		if !entry.locked {
			continue
		}
		if isBackgroundAlias(entry.path) {
			background[entry.path] = entry.value
			continue
		}
		for _, path := range managedTargets(result, entry) {
			result = policySet(result, path, cloneManagedValue(entry.value))
		}
	}
	if len(background) != 0 {
		result = maps.Clone(result)
		applyBackgroundSettings(result, background, policyContract.Defaults)
	}
	return result
}

func isBackgroundAlias(path string) bool {
	return path == "backgroundActivityProfile" || slices.Contains(legacyBackgroundIntervals, path)
}

func matchesManagedValue(actual, expected any) bool {
	left, right := asObject(actual), asObject(expected)
	if left == nil || right == nil {
		return reflect.DeepEqual(actual, expected)
	}
	for key, value := range left {
		locked, present := right[key]
		if !present || !matchesManagedValue(value, locked) {
			return false
		}
	}
	return true
}

func (s *Server) managedSettingError(path string) error {
	return &rpcFailure{object{"_tag": "ServerSettingsError", "settingsPath": s.settingsPath(), "operation": "write-managed-setting",
		"managedSetting": path, "managedBy": s.policy.data["organization"]}}
}

func (s *Server) checkManagedPatch(patch object) error {
	for _, lock := range s.policy.managedSettings() {
		if !lock.locked {
			continue
		}
		for _, path := range managedTargets(patch, lock) {
			if value, ok := policyGet(patch, path); ok && !matchesManagedValue(value, lock.value) {
				return s.managedSettingError(lock.path)
			}
		}
		if lock.path == "idleCompaction" {
			if legacy, ok := patch["compactIdleThreads"]; ok {
				mode := idleCompactionMode(object{"compactIdleThreads": legacy})
				if mode != lock.value && !(legacy == false && lock.value == "off") {
					return s.managedSettingError(lock.path)
				}
			}
		}
	}
	return nil
}

func removeManagedPath(raw object, parts []string) object {
	result := maps.Clone(raw)
	if len(parts) == 1 {
		delete(result, parts[0])
		return result
	}
	child := asObject(result[parts[0]])
	if child != nil {
		child = removeManagedPath(child, parts[1:])
		if len(child) == 0 {
			delete(result, parts[0])
		} else {
			result[parts[0]] = child
		}
	}
	return result
}

func restoreManagedTarget(raw, before object, path []string) object {
	if original, ok := policyGet(before, path); ok {
		return policySet(raw, path, original)
	}
	return removeManagedPath(raw, path)
}

func preserveSparseManagedDefault(stored, before, after, fallback any, hadStored, hasAfter bool) (any, bool) {
	if !hasAfter {
		return stored, hadStored && reflect.DeepEqual(stored, fallback)
	}
	if !hadStored && reflect.DeepEqual(before, after) {
		return nil, false
	}
	merged, defaults := asObject(after), asObject(fallback)
	if merged == nil || defaults == nil || asObject(before) == nil {
		return after, true
	}
	merged = maps.Clone(merged)
	for name, childDefault := range defaults {
		original, had := asObject(stored)[name]
		current, present := merged[name]
		next, keep := preserveSparseManagedDefault(original, asObject(before)[name], current, childDefault, had, present)
		if keep {
			merged[name] = next
		} else {
			delete(merged, name)
		}
	}
	return merged, hadStored || len(merged) > 0
}

func (s *Server) protectManagedWrite(stored, before, after object) (object, error) {
	for _, entry := range s.policy.managedSettings() {
		if !entry.locked {
			original, had := policyGet(stored, entry.parts)
			oldEffective, _ := policyGet(before, entry.parts)
			next, has := policyGet(after, entry.parts)
			if value, keep := preserveSparseManagedDefault(original, oldEffective, next, entry.value, had, has); keep {
				after = policySet(after, entry.parts, value)
			} else {
				after = removeManagedPath(after, entry.parts)
			}
			continue
		}
		for _, path := range managedTargets(after, entry) {
			next, present := policyGet(after, path)
			previous, _ := policyGet(before, path)
			// Background aliases can be regenerated from the user's saved profile.
			// Explicit alias edits were already checked before normalization.
			if !isBackgroundAlias(entry.path) && present && !reflect.DeepEqual(previous, next) && !matchesManagedValue(next, entry.value) {
				return nil, s.managedSettingError(entry.path)
			}
			after = restoreManagedTarget(after, stored, path)
		}
	}
	return after, nil
}

func cloneManagedSettings(raw object) object {
	out := maps.Clone(raw)
	for k, v := range raw {
		out[k] = cloneManagedValue(v)
	}
	return out
}

func cloneManagedValue(value any) any {
	switch v := value.(type) {
	case object:
		return cloneManagedSettings(v)
	case []any:
		result := slices.Clone(v)
		for i, item := range v {
			result[i] = cloneManagedValue(item)
		}
		return result
	default:
		return value
	}
}

func (d *policyDocument) lockedSettingPaths() []string {
	out := []string{}
	for _, entry := range d.managedSettings() {
		if entry.locked {
			out = append(out, entry.path)
		}
	}
	return out
}
