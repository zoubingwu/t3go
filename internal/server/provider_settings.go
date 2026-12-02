package server

import (
	"encoding/base64"
	"errors"
	"maps"
	"strings"
)

func slotPart(text string) string { return base64.RawURLEncoding.EncodeToString([]byte(text)) }

// Fields may contain one credential, a secret reference, or credentials keyed by host.
func mapProviderFields(id string, entry object, visit func(string, any) any) object {
	fields := asObject(entry["config"])
	if fields == nil {
		return entry
	}
	driver := rawString(entry, "driver")
	cfg := maps.Clone(fields)
	for _, field := range policyContract.Secrets.Providers[driver] {
		value, ok := fields[field]
		if !ok {
			continue
		}
		prefix := "provider-config-" + slotPart(id) + "-" + slotPart(driver) + "-" + slotPart(field)
		if _, literal := value.(string); literal || secretReference(value) {
			cfg[field] = visit(prefix, value)
			continue
		}
		perHost := object{}
		for key, item := range hostTokens(asObject(value)) {
			if _, literal := item.(string); literal || secretReference(item) {
				perHost[key] = visit(prefix+"-"+slotPart(key), item)
			}
		}
		cfg[field] = perHost
	}
	out := maps.Clone(entry)
	out["config"] = cfg
	return out
}

func (s *Server) instanceSettings(raw object, forClient bool) (object, error) {
	out := object{}
	for id, value := range raw {
		stored := asObject(value)
		entry := object{"driver": rawString(stored, "driver")}
		for _, key := range []string{"displayName", "accentColor"} {
			if text, ok := stored[key].(string); ok {
				entry[key] = strings.Trim(text, jsWhitespace)
			}
		}
		for _, key := range []string{"enabled", "config"} {
			if v, ok := stored[key]; ok {
				entry[key] = v
			}
		}
		// Older settings kept the enabled flag inside each driver's opaque config.
		if cfg := asObject(entry["config"]); cfg != nil {
			if enabled, ok := cfg["enabled"].(bool); ok {
				cfg = maps.Clone(cfg)
				delete(cfg, "enabled")
				entry["config"] = cfg
				entry["enabled"] = enabled && entry["enabled"] != false
			}
		}
		var fieldErr error
		entry = mapProviderFields(id, entry, func(slot string, v any) any {
			text, literal := v.(string)
			if !literal {
				return v
			}
			if text == secretMarker {
				data, err := s.readSlot(slot)
				if err != nil {
					fieldErr = err
				}
				text = string(data)
			}
			if forClient && text != "" {
				return secretMarker
			}
			return text
		})
		if fieldErr != nil {
			return nil, fieldErr
		}
		if vars, ok := stored["environment"].([]any); ok {
			env := make([]any, 0, len(vars))
			for _, item := range vars {
				variable := asObject(item)
				name := rawString(variable, "name")
				text := rawString(variable, "value")
				sensitive := variable["sensitive"] == true
				redacted := sensitive && variable["valueRedacted"] == true
				row := object{"name": name, "value": text, "sensitive": sensitive}
				switch {
				case secretReference(variable["secret"]):
					row["secret"], row["value"], row["sensitive"] = variable["secret"], "", true
				case redacted:
					data, err := s.readSlot("provider-env-" + slotPart(id) + "-" + slotPart(name))
					if err != nil {
						return nil, providerEnvError(err, id, name)
					}
					row["value"], row["valueRedacted"] = string(data), true
				}
				if forClient && sensitive {
					row["value"] = ""
					if text != "" && row["secret"] == nil {
						row["valueRedacted"] = true
					}
				}
				env = append(env, row)
			}
			entry["environment"] = env
		}
		out[id] = entry
	}
	return out, nil
}

func providerEnvError(err error, id, name string) error {
	var f *rpcFailure
	if errors.As(err, &f) {
		value := maps.Clone(f.value)
		value["providerInstanceId"], value["environmentVariable"] = id, name
		return &rpcFailure{value}
	}
	return err
}

// Read the stored instance credentials for provider processes under the same lock as settings writes.
func (s *Server) runtimeSettings() (object, error) {
	s.hostFiles.RLock()
	defer s.hostFiles.RUnlock()
	raw, err := readSettingsData(s.settingsPath())
	if err != nil {
		return nil, err
	}
	s.applyModeCeiling(raw)
	instances, err := s.instanceSettings(asObject(raw["providerInstances"]), false)
	if err == nil {
		raw["providerInstances"] = instances
	}
	return raw, err
}
