package server

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"os/exec"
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
	raw, _ := readSettingsData(s.settingsPath())
	if raw == nil {
		raw = object{}
	}
	s.applyModeCeiling(raw)
	var result object
	if e := json.Unmarshal(defaults, &result); e != nil {
		return nil, e
	}
	for k, v := range raw {
		if _, known := result[k]; (known || k == "defaultThreadEnvMode") && !slices.Contains(protectedSettings, k) {
			if k == "sourceControlWritingStyle" || k == "backgroundActivity" {
				if fields := asObject(v); fields != nil {
					maps.Copy(asObject(result[k]), fields)
					continue
				}
			}
			result[k] = v
		}
	}
	instances, err := s.instanceSettings(asObject(raw["providerInstances"]), true)
	if err != nil {
		return nil, err
	}
	result["providerInstances"] = instances
	result["secretProviders"] = visibleSecretProviders(asObject(raw["secretProviders"]))
	if !s.generatorsRestricted() {
		generators, err := s.visibleGenerators(asObject(raw["textGenerators"]))
		if err != nil {
			return nil, err
		}
		result["textGenerators"] = generators
	}
	if fields := githubHostSettings(raw); fields != nil {
		visible, err := s.visibleGithubSettings(fields)
		if err != nil {
			return nil, err
		}
		result["sourceControlHosts"] = object{"github": visible}
	}
	s.restrictModelSelections(result)
	return result, nil
}
func (s *Server) writeSettings(raw object) error {
	b, e := json.MarshalIndent(raw, "", "  ")
	if e != nil {
		return e
	}
	return writeConfigFileAtomically(s.settingsPath(), append(b, '\n'))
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

func (s *Server) changeSettings(change func(object) error) (object, error) {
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
	before := githubHostSettings(raw)
	var beforeProjects object
	if s.policy.allowedDrivers() != nil {
		beforeProjects = maps.Clone(asObject(raw[projectOverrides]))
	}
	beforeInstances := asObject(raw["providerInstances"])
	beforeGenerators := asObject(raw["textGenerators"])
	beforeSecretProviders := asObject(raw["secretProviders"])
	if e = change(raw); e != nil {
		return nil, e
	}
	if e = s.vetDriverChanges(raw, beforeInstances, beforeProjects); e != nil {
		return nil, e
	}
	if e = s.persistSettings(raw, before, beforeInstances, beforeGenerators, beforeSecretProviders); e != nil {
		return nil, e
	}
	settings, e := s.settings()
	if e == nil {
		s.publishConfig(object{"version": 1, "type": "settingsUpdated", "payload": object{"settings": settings}})
	}
	return settings, e
}

func (s *Server) updateSettings(patch, mutation object) (object, error) {
	return s.changeSettings(func(raw object) error {
		if err := s.patchInstances(raw, patch, mutation); err != nil {
			return err
		}
		var spec object
		if e := json.Unmarshal(defaults, &spec); e != nil {
			return e
		}
		applyEnvironmentPreferences(raw, patch, spec)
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
			expected, known := spec[k]
			if !known || slices.Contains([]string{"projectSettingsFolded", "defaultTheme", "defaultAppearance", "defaultThemeSetAt", "defaultAppearanceSetAt"}, k) {
				continue
			}
			if k == "secretProviders" {
				if err := s.patchSecretProviders(raw, asObject(v)); err != nil {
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
				if e := patchGithubSettings(raw, asObject(v)); e != nil {
					return e
				}
				continue
			}
			if slices.Contains(protectedSettings, k) {
				return errors.New("unsupported setting: " + k)
			}
			if k == "worktreeSubmodules" && v == nil {
				delete(raw, k)
				continue
			}
			if slices.Contains([]string{"worktreeSubmodules", "defaultProjectScripts", "sidebarAutoSettleAfterDays", "reviewGuideModelSelection", "sourceControlWriterModelSelection"}, k) {
				var err error
				v, err = projectSettingValue(k, v, settingPath(`["patch"]`, k))
				if err != nil {
					return err
				}
			} else {
				switch expected.(type) {
				case string, bool, float64:
					if reflect.TypeOf(v) != reflect.TypeOf(expected) {
						return errors.New("invalid setting: " + k)
					}
				default:
					return errors.New("unsupported structured setting: " + k)
				}
			}
			if reflect.DeepEqual(expected, v) {
				delete(raw, k)
			} else {
				raw[k] = v
			}
		}
		if projectPatch {
			return applyProjectPatch(raw, patch)
		}
		return nil
	})
}

func (s *Server) saveProjectSettings(id, op string, m object) error {
	values := object{}
	for from, to := range map[string]string{"scripts": "defaultProjectScripts", "autoPull": "defaultAutoPull", "defaultModelSelection": "defaultModelSelection", "defaultThreadEnvMode": "defaultThreadEnvMode"} {
		if v, ok := m[from]; ok && (op == "project.update" || op == "project.create" && from == "scripts") {
			values[to] = v
		}
	}
	if len(values) == 0 && op != "project.delete" {
		return nil
	}
	_, e := s.changeSettings(func(raw object) error {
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
	editors := []string{}
	for _, pair := range [][2]string{{"code", "vscode"}, {"cursor", "cursor"}, {"zed", "zed"}, {"idea", "idea"}} {
		if _, e := exec.LookPath(pair[0]); e == nil {
			editors = append(editors, pair[1])
		}
	}
	editors = append(editors, "file-manager")
	s.mu.Lock()
	providers := s.providers.ordered
	if providers == nil {
		providers = []object{}
	}
	s.mu.Unlock()
	cfg := object{"environment": s.descriptor(), "auth": s.authDescriptor(), "cwd": s.Cwd, "hostname": host, "keybindingsConfigPath": filepath.Join(s.dir, "keybindings.json"), "keybindings": keys.Keys, "issues": keys.Issues, "providers": providers, "availableEditors": editors, "remoteOpenTargets": []any{}, "directEndpoints": []any{}, "observability": object{"logsDirectoryPath": filepath.Join(s.dir, "logs"), "localTracingEnabled": true, "otlpTracesEnabled": false, "otlpMetricsEnabled": false, "otlpLogsEnabled": false, "relayTracingAllowed": false}, "settings": settings, "newProjectsRoot": filepath.Join(s.Base, "projects"), "serverTime": now()}
	if s.policy != nil {
		summary := object{"organization": s.policy.data["organization"], "lockedSettings": []string{}}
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
