package server

import (
	"cmp"
	"maps"
	"slices"
)

func (d *policyDocument) allowedDrivers() []any {
	if d == nil {
		return nil
	}
	return arrayField(asObject(asObject(d.data["limits"])["providers"]), "allowedDrivers")
}

func (d *policyDocument) driverAllowed(driver string) bool {
	allowed := d.allowedDrivers()
	return allowed == nil || slices.Contains(allowed, any(driver))
}

func instanceDriver(instances object, id string) string {
	return cmp.Or(rawString(asObject(instances[id]), "driver"), id)
}

func (s *Server) driverRefusal(id, driver string) error {
	return &rpcFailure{object{"_tag": "ServerSettingsError", "settingsPath": s.settingsPath(), "operation": "use-disallowed-provider", "providerInstanceId": id, "providerLabel": cmp.Or(policyContract.Drivers[driver].Label, driver), "managedBy": s.policy.data["organization"]}}
}

func (s *Server) vetDriverChanges(raw, oldInstances, oldProjects object) error {
	if s.policy.allowedDrivers() == nil {
		return nil
	}
	instances := asObject(raw["providerInstances"])
	for _, id := range slices.Sorted(maps.Keys(instances)) {
		entry := asObject(instances[id])
		driver := instanceDriver(instances, id)
		if s.policy.driverAllowed(driver) || !providerConfigEnabled(entry, driver) {
			continue
		}
		old := asObject(oldInstances[id])
		if old == nil && id != driver || old != nil && (old["driver"] != driver || !providerConfigEnabled(old, driver)) {
			return s.driverRefusal(id, driver)
		}
	}
	for project, v := range asObject(raw[projectOverrides]) {
		old := asObject(asObject(oldProjects[project])["providerInstances"])
		for id, override := range asObject(asObject(v)["providerInstances"]) {
			driver := instanceDriver(instances, id)
			if asObject(override)["enabled"] == true && asObject(old[id])["enabled"] != true && !s.policy.driverAllowed(driver) {
				return s.driverRefusal(id, driver)
			}
		}
	}
	return nil
}

// Runtime consumers must honor the policy even if a project enabled the instance on disk.
func (s *Server) restrictRuntimeDrivers(raw object) {
	if s.policy.allowedDrivers() == nil {
		return
	}
	entries := providerEntries(raw)
	for id, value := range entries {
		entry := asObject(value)
		if s.policy.driverAllowed(rawString(entry, "driver")) {
			continue
		}
		entry["enabled"] = false
		for _, p := range asObject(raw[projectOverrides]) {
			if override := asObject(asObject(asObject(p)["providerInstances"])[id]); override != nil {
				override["enabled"] = false
			}
		}
	}
	raw["providerInstances"] = entries
	delete(raw, "textGenerators")
}

func (s *Server) restrictModelSelections(settings object) {
	if s.policy.allowedDrivers() == nil {
		return
	}
	entries := asObject(settings["providerInstances"])
	for _, name := range []string{"sourceControlWriterModelSelection", "reviewGuideModelSelection"} {
		if choice := asObject(settings[name]); choice != nil && !s.policy.driverAllowed(instanceDriver(entries, rawString(choice, "instanceId"))) {
			settings[name] = nil
		}
	}
	id := rawString(asObject(settings["textGenerationModelSelection"]), "instanceId")
	if s.policy.driverAllowed(instanceDriver(entries, id)) && projectProviderEnabled(settings, "", id) {
		return
	}
	models := map[string]string{"codex": "gpt-6-luna", "claudeAgent": "claude-haiku-5-5", "cursor": "composer-2", "grok": "grok-build", "muse": "default", "pi": "default", "opencode": "opencode/big-pickle", "antigravity": "antigravity-default"}
	type candidate struct{ id, driver string }
	var candidates []candidate
	for _, driver := range []string{"codex", "claudeAgent", "cursor", "grok", "muse", "pi", "opencode", "antigravity"} {
		candidates = append(candidates, candidate{driver, driver})
	}
	for _, id := range slices.Sorted(maps.Keys(entries)) {
		candidates = append(candidates, candidate{id, instanceDriver(entries, id)})
	}
	for _, c := range candidates {
		id, driver := c.id, instanceDriver(entries, c.id)
		model := models[c.driver]
		if model == "" || !s.policy.driverAllowed(driver) || !projectProviderEnabled(settings, "", id) {
			continue
		}
		thread := asObject(settings["defaultModelSelection"])
		if thread["instanceId"] == id {
			slug := rawString(thread, "model")
			cfg := asObject(asObject(entries[id])["config"])
			if slices.ContainsFunc(arrayField(cfg, "customModels"), func(v any) bool { return v == slug || rawString(asObject(v), "slug") == slug }) {
				model = slug
			}
		}
		settings["textGenerationModelSelection"] = object{"instanceId": id, "model": model}
		return
	}
}
