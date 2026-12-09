package server

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
)

// These fields can contain credentials or executable configuration. Their
// client representation requires the corresponding secret/provider adapter.
var protectedSettings = []string{"cloudSpeechCredentials", "providerInstances", "sourceControlHosts", "usageLimitSources", "textGenerators", "secretProviders", "observability", "projectProviderInstanceOverrides"}

func (s *Server) settingsPath() string { return filepath.Join(s.dir, "settings.json") }
func (s *Server) settings() (object, error) {
	s.hostFiles.RLock()
	defer s.hostFiles.RUnlock()
	raw, _ := s.readEffectiveSettings()
	if raw == nil {
		raw = s.policy.applyManagedSettings(object{})
	}
	s.applyModeCeiling(raw)
	eachMcpVariable(raw, func(v mcpVariable) {
		if v.value["sensitive"] == true && rawString(v.value, "value") != "" {
			v.value["value"] = ""
			v.value["valueRedacted"] = true
		}
		delete(v.value, "storedAs")
	})
	var result object
	if e := json.Unmarshal(defaults, &result); e != nil {
		return nil, e
	}
	for k, v := range raw {
		if _, known := result[k]; (known || k == "defaultThreadEnvMode") && !slices.Contains(protectedSettings, k) {
			if k == "sourceControlWritingStyle" || k == "backgroundActivity" || k == "storageCleanup" {
				if fields := asObject(v); fields != nil {
					maps.Copy(asObject(result[k]), fields)
					continue
				}
			}
			result[k] = v
		}
	}
	result["idleCompaction"] = idleCompactionMode(raw)
	result["compactIdleThreads"] = result["idleCompaction"] == "beforeCacheExpires"
	instances, err := s.instanceSettings(asObject(raw["providerInstances"]), true)
	if err != nil {
		return nil, err
	}
	result["providerInstances"] = instances
	result["secretProviders"] = visibleSecretProviders(asObject(raw["secretProviders"]))
	if entries := asObject(raw["usageLimitSources"]); len(entries) > 0 {
		result["usageLimitSources"] = mapUsageLimitKeys(entries, s.clientSecretReader(&err))
		if err != nil {
			return nil, err
		}
	}
	if !s.generatorsRestricted() {
		generators, err := s.visibleGenerators(asObject(raw["textGenerators"]))
		if err != nil {
			return nil, err
		}
		result["textGenerators"] = generators
	}
	hosts := object{}
	if fields := asObject(asObject(raw["sourceControlHosts"])["gitlab"]); fields != nil {
		hosts["gitlab"] = fields
	}
	if fields := githubHostSettings(raw); fields != nil {
		visible, err := s.visibleGithubSettings(fields)
		if err != nil {
			return nil, err
		}
		hosts["github"] = visible
	}
	result["sourceControlHosts"] = hosts
	s.restrictModelSelections(result)
	return result, nil
}
func (s *Server) writeSettings(raw object) error {
	b, e := json.MarshalIndent(raw, "", "  ")
	if e != nil {
		return e
	}
	if err := writeConfigFileAtomically(s.settingsPath(), append(b, '\n')); err != nil {
		return err
	}
	s.mcpThreads.interruptGatewayStreams("")
	return nil
}

func (s *Server) initProjectSettings() error {
	raw, e := readSettingsData(s.settingsPath())
	if e != nil {
		return nil
	} // Leave an unreadable settings file available for recovery.
	changed, e := s.reconcileProjectSettings(raw, true)
	if e != nil {
		return e
	}
	return s.migrateGithubSettings(raw, changed, false)
}

func (s *Server) changeSettings(patch object, change func(object) error) (object, error) {
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	raw, e := readSettingsData(s.settingsPath())
	if e != nil {
		return nil, e
	}
	if _, e = s.reconcileProjectSettings(raw, false); e != nil {
		return nil, e
	}
	if asObject(raw["github"]) != nil {
		if e = s.migrateGithubSettings(raw, false, true); e != nil {
			return nil, e
		}
	}
	var stored, effective object
	if s.policy != nil && len(s.policy.settings) != 0 {
		stored = cloneManagedSettings(raw)
		raw = cloneManagedSettings(s.policy.fillManagedDefaults(raw))
		effective = cloneManagedSettings(raw)
	}
	beforeTools := cloneManagedSettings(object{"mcpServers": raw["mcpServers"], projectOverrides: raw[projectOverrides]})
	before := githubHostSettings(raw)
	var beforeProjects object
	if s.policy.allowedDrivers() != nil {
		beforeProjects = maps.Clone(asObject(raw[projectOverrides]))
	}
	beforeInstances := asObject(raw["providerInstances"])
	beforeGenerators := asObject(raw["textGenerators"])
	beforeUsageLimits := asObject(raw["usageLimitSources"])
	beforeSecretProviders := asObject(raw["secretProviders"])
	if e = change(raw); e != nil {
		return nil, e
	}
	if stored != nil {
		raw, e = s.protectManagedWrite(stored, effective, raw, patch)
		if e != nil {
			return nil, e
		}
		beforeTools = object{"mcpServers": stored["mcpServers"], projectOverrides: stored[projectOverrides]}
		before, beforeInstances = githubHostSettings(stored), asObject(stored["providerInstances"])
		beforeGenerators, beforeUsageLimits = asObject(stored["textGenerators"]), asObject(stored["usageLimitSources"])
		beforeSecretProviders = asObject(stored["secretProviders"])
	}
	if e = s.vetDriverChanges(raw, beforeInstances, beforeProjects); e != nil {
		return nil, e
	}
	if e = s.persistSettings(raw, beforeTools, before, beforeInstances, beforeGenerators, beforeSecretProviders, beforeUsageLimits); e != nil {
		return nil, e
	}
	settings, e := s.settings()
	if e == nil {
		s.publishConfig(object{"version": 1, "type": "settingsUpdated", "payload": object{"settings": settings}})
	}
	return settings, e
}

func (s *Server) updateSettings(patch, mutation object) (object, error) {
	return s.changeSettings(patch, func(raw object) error {
		if err := s.patchInstances(raw, patch, mutation); err != nil {
			return err
		}
		spec, e := s.policy.settingsWriteDefaults()
		if e != nil {
			return e
		}
		applyEnvironmentPreferences(raw, patch, spec)
		if err := applyModelSettings(raw, patch, spec); err != nil {
			return err
		}
		preferences := storageContracts.Nodes[storageContracts.Roots["EnvironmentPreferencesPatch"]].Fields
		projectPatch := false
		for k, v := range patch {
			if _, handled := preferences[k]; handled {
				continue
			}
			if _, ok := projectMirrors[k]; ok || k == projectOverrides {
				projectPatch = true
				continue
			}
			if _, known := spec[k]; !known || slices.Contains([]string{"projectSettingsFolded", "previousWorktreesDirectories", "defaultTheme", "defaultAppearance", "defaultThemeSetAt", "defaultAppearanceSetAt", "textGenerationModelSelection", "favorites", "providerModelPreferences", "worktreeCleanup", "idleCompaction", "compactIdleThreads"}, k) {
				continue
			}
			if k == "secretProviders" {
				if err := s.patchSecretProviders(raw, asObject(v)); err != nil {
					return err
				}
				continue
			}
			if k == "usageLimitSources" {
				if err := patchUsageLimits(raw, v); err != nil {
					return err
				}
				continue
			}
			if k == "textGenerators" {
				patchGenerators(raw, asObject(v))
				continue
			}
			if k == "providerInstances" {
				continue
			}
			if k == "sourceControlHosts" {
				if e := patchSourceControlSettings(raw, asObject(v)); e != nil {
					return e
				}
				continue
			}
			if slices.Contains(protectedSettings, k) {
				return errors.New("unsupported setting: " + k)
			}
			v, err := standardSettingPatch(raw, spec, k, v)
			if err != nil {
				return err
			}
			if k == "storageCleanup" && len(asObject(v)) == 0 || reflect.DeepEqual(spec[k], v) {
				delete(raw, k)
			} else {
				raw[k] = v
			}
		}
		if err := applyWorktreeCleanup(raw, patch, spec); err != nil {
			return err
		}
		if err := applyIdleCompaction(raw, patch); err != nil {
			return err
		}
		if projectPatch {
			return applyProjectPatch(raw, patch)
		}
		return nil
	})
}

func projectSettingChanges(op string, m object) object {
	values := object{}
	for from, to := range map[string]string{"scripts": "defaultProjectScripts", "autoPull": "defaultAutoPull", "defaultModelSelection": "defaultModelSelection", "defaultThreadEnvMode": "defaultThreadEnvMode"} {
		if v, ok := m[from]; ok && (op == "project.update" || op == "project.create" && from == "scripts") {
			values[to] = v
		}
	}
	return values
}

func (s *Server) saveProjectSettings(id, op string, values object) error {
	if len(values) == 0 && op != "project.delete" {
		return nil
	}
	_, e := s.changeSettings(nil, func(raw object) error {
		entries := asObject(raw[projectOverrides])
		if entries == nil {
			entries = object{}
		}
		entry := maps.Clone(asObject(entries[id]))
		if entry == nil {
			entry = object{}
		}
		if op == "project.delete" {
			entry = deletedProjectEntry(entry)
		} else {
			for k, v := range values {
				if v == nil {
					delete(entry, k)
					continue
				}
				out, err := projectSettingValue(k, v, settingPath("", k))
				if err != nil {
					return err
				}
				entry[k] = out
			}
		}
		setSparseMap(entries, id, entry)
		storeProjectEntries(raw, entries)
		return nil
	})
	return e
}
func (s *Server) config() (object, error) {
	settings, e := s.settings()
	if e != nil {
		return nil, e
	}
	keys, e := s.keySnapshot()
	if e != nil {
		return nil, e
	}
	host, _ := os.Hostname()
	editors, revealKind := s.availableEditors()
	s.mu.Lock()
	usage := s.usageLimitSnapshots
	providers := s.providers.ordered
	if providers == nil {
		providers = []object{}
	}
	s.mu.Unlock()
	cfg := object{"environment": s.descriptor(), "auth": s.authDescriptor(), "cwd": s.Cwd, "hostname": host, "keybindingsConfigPath": filepath.Join(s.dir, "keybindings.json"), "keybindings": keys.Keys, "issues": keys.Issues, "providers": providers, "availableEditors": editors, "remoteOpenTargets": []any{}, "directEndpoints": []any{}, "observability": object{"logsDirectoryPath": filepath.Join(s.dir, "logs"), "localTracingEnabled": true, "otlpTracesEnabled": false, "otlpMetricsEnabled": false, "otlpLogsEnabled": false, "relayTracingAllowed": false}, "settings": settings, "newProjectsRoot": filepath.Join(s.Base, "projects"), "serverTime": now()}
	if usage != nil {
		cfg["usageLimitSources"] = usage
	}
	if revealKind != "" {
		cfg["shellRevealInFileManager"], cfg["shellRevealInFileManagerKind"] = true, revealKind
	}
	if s.policy != nil {
		summary := object{"organization": s.policy.data["organization"], "lockedSettings": s.policy.lockedSettingPaths()}
		for _, k := range []string{"supportUrl", "limits"} {
			if v, ok := s.policy.data[k]; ok {
				summary[k] = v
			}
		}
		if limits, ok := summary["limits"].(object); ok {
			limits = maps.Clone(limits)
			delete(limits, "connect")
			if !s.policy.allowsConnect() {
				limits["connect"] = false
			}
			delete(limits, "providers")
			providers := object{}
			if allowed := s.policy.allowedDrivers(); allowed != nil {
				providers["allowedDrivers"] = allowed
			}
			if s.policy.modeCeiling() != "" {
				fields := object{}
				for name, driver := range policyContract.Drivers {
					fields[name] = driver.CeilingFields
				}
				providers["lockedInstanceFields"] = fields
			}
			if len(providers) > 0 {
				limits["providers"] = providers
			}
			summary["limits"] = limits
		}
		cfg["managedPolicy"] = summary
	}
	cfg["featureFlags"] = object{"secretProviders": s.secretProviders, "tanstackSource": false}
	cfg["secretProviderSettings"] = true
	cfg["secretReferences"] = true
	cfg["secretRequestReferences"] = true
	cfg["shellThreadFamilies"] = true
	cfg["shellOlderSettled"] = true
	cfg["threadLinkMetadata"] = true
	cfg["threadFind"] = true
	cfg["threadFindProgressive"] = true
	if root, err := s.scratchRoot(); err == nil {
		cfg["scratchWorkspaceRoot"] = root
	}
	return cfg, nil
}
