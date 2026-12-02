package server

import (
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"

	weburl "github.com/nationallibraryofnorway/whatwg-url/url"
)

func (s *Server) generatorsRestricted() bool {
	if s.policy == nil {
		return false
	}
	_, restricted := policyGet(s.policy.data, []string{"limits", "providers", "allowedDrivers"})
	return restricted
}

func generatorKeySlot(id string) string {
	return "text-generator-" + slotPart(id) + "-" + slotPart("apiKey")
}

func mapGeneratorKeys(entries object, visit func(string, any) any) object {
	result := object{}
	for id, value := range entries {
		entry := maps.Clone(asObject(value))
		if key, ok := entry["apiKey"]; ok {
			entry["apiKey"] = visit(generatorKeySlot(id), key)
		}
		result[id] = entry
	}
	return result
}

func (s *Server) visibleGenerators(entries object) (object, error) {
	decoded := object{}
	for id, raw := range entries {
		if cfg, ok := decodeStoredShape(storageContracts.Roots["TextGeneratorConfig"], raw, ""); ok {
			decoded[id] = cfg
		}
	}
	var err error
	visible := mapGeneratorKeys(decoded, s.clientSecretReader(&err))
	return visible, err
}

func decodeGeneratorPatch(patch object) error {
	v, present := patch["textGenerators"]
	if !present {
		return nil
	}
	entries := asObject(v)
	const where = `["patch"]["textGenerators"]`
	if entries == nil {
		return errors.New("Expected object\n  at " + where)
	}
	next := object{}
	for _, id := range slices.Sorted(maps.Keys(entries)) {
		path := settingPath(where, id)
		shape := storageContracts.Roots["ProviderInstanceId"]
		key, valid := decodeStoredShape(shape, id, "")
		if !valid {
			return settingShapeError(shape, id, path)
		}
		var value any
		if raw := entries[id]; raw != nil {
			shape = storageContracts.Roots["TextGeneratorConfig"]
			value, valid = decodeStoredShape(shape, raw, "")
			if !valid {
				return settingShapeError(shape, raw, path)
			}
			if !validPolicySettingValue("textGenerators", object{id: value}) {
				return errors.New("Expected <filter>\n  at " + settingPath(path, "baseUrl"))
			}
		}
		next[key.(string)] = value
	}
	patch["textGenerators"] = next
	return nil
}

func generatorDestination(v object) string {
	address := rawString(v, "baseUrl")
	u, err := weburl.Parse(address)
	if err != nil {
		return address
	}
	u.SetPathname(strings.TrimRight(u.Pathname(), "/"))
	return u.Href(false)
}

func patchGenerators(raw, patch object) {
	entries := maps.Clone(asObject(raw["textGenerators"]))
	if entries == nil {
		entries = object{}
	}
	for id, value := range patch {
		if value == nil {
			delete(entries, id)
			continue
		}
		entry := maps.Clone(asObject(value))
		prev := asObject(entries[id])
		key := entry["apiKey"]
		if (key == secretMarker || secretReference(key) && reflect.DeepEqual(prev["apiKey"], key)) && prev != nil && generatorDestination(entry) != generatorDestination(prev) {
			entry["apiKey"] = ""
		}
		entries[id] = entry
	}
	setSparseMap(raw, "textGenerators", entries)
}
