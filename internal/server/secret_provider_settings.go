package server

import (
	"maps"
	"slices"
)

func decodeSecretProviderPatch(patch object) error {
	v, present := patch["secretProviders"]
	if !present {
		return nil
	}
	const path = `["patch"]["secretProviders"]`
	shape := storageContracts.Roots["SecretProvidersPatch"]
	value, ok := decodeStoredShape(shape, v, "")
	if !ok {
		return settingShapeError(shape, v, path)
	}
	next := object{}
	keyShape := policyContract.RecordKeys["secretProviders"]
	for _, id := range slices.Sorted(maps.Keys(asObject(value))) {
		key, ok := decodeStoredShape(keyShape, id, "")
		if !ok {
			return settingShapeError(keyShape, id, settingPath(path, id))
		}
		next[key.(string)] = asObject(value)[id]
	}
	patch["secretProviders"] = next
	return nil
}

func visibleSecretProviders(entries object) object {
	out := object{}
	for id, v := range entries {
		if _, ok := decodeStoredShape(policyContract.RecordKeys["secretProviders"], id, ""); !ok {
			continue
		}
		value, ok := decodeStoredShape(storageContracts.Roots["SecretProviderConfig"], v, "")
		if !ok {
			continue
		}
		entry := asObject(value)
		if entry["kind"] != "one_password" {
			delete(entry, "config")
		}
		out[id] = entry
	}
	return out
}

func (s *Server) patchSecretProviders(raw, patch object) error {
	entries := maps.Clone(asObject(raw["secretProviders"]))
	if entries == nil {
		entries = object{}
	}
	for _, id := range slices.Sorted(maps.Keys(patch)) {
		v := patch[id]
		if v == nil {
			delete(entries, id)
			continue
		}
		e := asObject(v)
		kind := rawString(e, "kind")
		problem := ""
		if kind != "one_password" {
			problem = "Unsupported secret provider kind: " + kind + "."
		} else if !opAccount.MatchString(rawString(asObject(e["config"]), "account")) {
			problem = "Invalid " + kind + " config for secret provider " + id + "."
		}
		if problem != "" {
			return &rpcFailure{object{"_tag": "ServerSettingsError", "operation": "write-secret-provider", "settingsPath": s.settingsPath(), "cause": object{"name": "Error", "message": problem}}}
		}
		entries[id] = v
	}
	setSparseMap(raw, "secretProviders", entries)
	return nil
}

func clearRemovedSecretReferences(raw, before object) {
	next := asObject(raw["secretProviders"])
	removed := map[string]bool{}
	for id := range before {
		if _, ok := next[id]; !ok {
			removed[id] = true
		}
	}
	if len(removed) == 0 {
		return
	}
	removedRef := func(v any) bool { return removed[rawString(asObject(v), "provider")] && secretReference(v) }
	clearFields := func(fields object, keys []string) {
		visitSecretFields(fields, keys, func(container object, key string, ref object) {
			if removedRef(ref) {
				container[key] = ""
			}
		})
	}
	visitServiceSecrets(raw, clearFields)
	slots := policyContract.Secrets
	for _, v := range asObject(raw["providerInstances"]) {
		e := asObject(v)
		clearFields(asObject(e["config"]), slots.Providers[rawString(e, "driver")])
		if vars, ok := e["environment"].([]any); ok {
			e["environment"] = slices.DeleteFunc(vars, func(item any) bool {
				return removedRef(asObject(item)["secret"]) || removedRef(asObject(item)["value"])
			})
		}
	}
}

func visitSecretFields(fields object, keys []string, visit func(object, string, object)) {
	for _, key := range keys {
		value := fields[key]
		if secretReference(value) {
			visit(fields, key, asObject(value))
			continue
		}
		all := asObject(value)
		for name, item := range all {
			if secretReference(item) {
				visit(all, name, asObject(item))
			}
		}
	}
}

func visitServiceSecrets(raw object, visit func(object, []string)) {
	slots := policyContract.Secrets
	visit(asObject(raw["cloudSpeechCredentials"]), slots.CloudSpeechCredentials)
	for id, v := range asObject(raw["sourceControlHosts"]) {
		visit(asObject(v), slots.Hosts[id])
	}
	for name, fields := range map[string][]string{"textGenerators": slots.TextGenerators, "usageLimitSources": slots.UsageLimitSources} {
		for _, v := range asObject(raw[name]) {
			visit(asObject(v), fields)
		}
	}
	for name, fields := range map[string][]string{"easDeviceHosts": slots.EasDeviceHosts, "simlockDeviceHosts": slots.SimlockDeviceHosts} {
		for _, v := range arrayField(raw, name) {
			visit(asObject(v), fields)
		}
	}
}
