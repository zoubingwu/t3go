package server

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
)

func serverSettingField(key string) int {
	return storageContracts.Nodes[storageContracts.Roots["ServerSettings"]].Fields[key]
}

func serverSettingValue(key string, value any, path string) (any, error) {
	id := serverSettingField(key)
	out, ok := decodeStoredShape(id, value, key)
	if !ok {
		return nil, settingShapeError(id, value, path)
	}
	return out, nil
}

func standardSettingPatch(raw, defaults object, key string, value any) (any, error) {
	path := settingPath(`["patch"]`, key)
	switch key {
	case "agentFeedback", "deviceHosts", "easDeviceHosts", "simlockDeviceHosts":
		return nil, fmt.Errorf("unsupported structured setting: %s", key)
	case "mcpServers", "usageModelAliases", "usagePriceOverrides":
		patch, ok := value.(object)
		if !ok {
			return nil, fmt.Errorf("Expected object\n  at %s", path)
		}
		entries := object{}
		maps.Copy(entries, asObject(raw[key]))
		id := *storageContracts.Nodes[serverSettingField(key)].Index
		for _, name := range slices.Sorted(maps.Keys(patch)) {
			value := patch[name]
			normalized := strings.Trim(name, jsWhitespace)
			entryPath := settingPath(path, name)
			if key == "mcpServers" && !validMcpName(normalized) {
				return nil, fmt.Errorf("Invalid MCP server name at %s", entryPath)
			}
			if normalized == "" {
				return nil, fmt.Errorf("Expected a non-blank string\n  at %s", entryPath)
			}
			if value == nil {
				delete(entries, normalized)
				continue
			}
			out, ok := decodeStoredShape(id, value, "")
			if !ok {
				return nil, settingShapeError(id, value, entryPath)
			}
			entries[normalized] = out
		}
		return entries, nil
	}

	out, err := serverSettingValue(key, value, path)
	if err != nil {
		return nil, err
	}
	switch key {
	case "storageCleanup", "offeredSourceControlProviders":
		merged := object{}
		maps.Copy(merged, asObject(raw[key]))
		for field := range asObject(value) {
			if v, ok := asObject(out)[field]; ok {
				if expected, has := asObject(defaults[key])[field]; has && reflect.DeepEqual(v, expected) {
					delete(merged, field)
				} else {
					merged[field] = v
				}
			}
		}
		out = merged
	case "worktreesDirectory":
		if previous := rawString(raw, key); previous != out {
			dirs := slices.DeleteFunc(slices.Clone(arrayField(raw, "previousWorktreesDirectories")), func(dir any) bool { return dir == out })
			if previous != "" && !slices.Contains(dirs, any(previous)) {
				dirs = append(dirs, previous)
			}
			if len(dirs) == 0 {
				delete(raw, "previousWorktreesDirectories")
			} else {
				raw["previousWorktreesDirectories"] = dirs
			}
		}
	}
	return out, nil
}

func applyWorktreeCleanup(raw, patch, defaults object) error {
	value, present := patch["worktreeCleanup"]
	if !present {
		return nil
	}
	if rawString(asObject(value), "mode") == "custom" {
		input := asObject(asObject(value)["rules"])
		if input == nil {
			return fmt.Errorf("Expected object\n  at [\"patch\"][\"worktreeCleanup\"][\"rules\"]")
		}
		rules := object{}
		for _, k := range []string{"worktreeKeepWhen", "worktreeAfterDays", "worktreeSettledAfterDays", "worktreeOnMerge", "worktreeOnDelete", "worktreeUnchanged"} {
			rules[k] = asObject(defaults["storageCleanup"])[k]
			if v, ok := asObject(raw["storageCleanup"])[k]; ok {
				rules[k] = v
			}
		}
		maps.Copy(rules, asObject(asObject(raw["worktreeCleanup"])["rules"]))
		maps.Copy(rules, input)
		value = object{"mode": "custom", "rules": rules}
	}
	out, err := serverSettingValue("worktreeCleanup", value, `["patch"]["worktreeCleanup"]`)
	if err != nil {
		return err
	}
	if out == nil {
		delete(raw, "worktreeCleanup")
	} else {
		raw["worktreeCleanup"] = out
	}
	return nil
}

func idleCompactionMode(raw object) string {
	if mode := rawString(raw, "idleCompaction"); mode != "" {
		return mode
	}
	if mode := rawString(raw, "compactIdleThreads"); mode != "" {
		return mode
	}
	if raw["compactIdleThreads"] == true {
		return "beforeCacheExpires"
	}
	return "onReturn"
}

func applyIdleCompaction(raw, patch object) error {
	next, modern := patch["idleCompaction"]
	legacy, hasLegacy := patch["compactIdleThreads"]
	if hasLegacy {
		if _, err := serverSettingValue("compactIdleThreads", legacy, `["patch"]["compactIdleThreads"]`); err != nil {
			return err
		}
	}
	switch {
	case modern:
		if _, err := serverSettingValue("idleCompaction", next, `["patch"]["idleCompaction"]`); err != nil {
			return err
		}
	case !hasLegacy:
		return nil
	case legacy == true:
		next = "beforeCacheExpires"
	case legacy == false:
		next = "onReturn"
		if idleCompactionMode(raw) == "off" {
			next = "off"
		}
	default:
		next = legacy
	}
	raw["idleCompaction"] = next
	if next == "beforeCacheExpires" {
		raw["compactIdleThreads"] = true
	} else {
		delete(raw, "compactIdleThreads")
	}
	return nil
}
