package server

import (
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
)

func decodeInstancePatch(input object) error {
	patch := asObject(input["patch"])
	if v, ok := patch["providerInstances"]; ok {
		where := settingPath(`["patch"]`, "providerInstances")
		values := asObject(v)
		if values == nil {
			return errors.New("Expected object\n  at " + where)
		}
		instances := object{}
		for _, id := range slices.Sorted(maps.Keys(values)) {
			key, valid := decodeStoredShape(storageContracts.Roots["ProviderInstanceId"], id, "")
			if !valid {
				return settingShapeError(storageContracts.Roots["ProviderInstanceId"], id, settingPath(where, id))
			}
			shape := storageContracts.Roots["ProviderInstanceWire"]
			entry, valid := decodeStoredShape(shape, values[id], "")
			if !valid {
				return settingShapeError(shape, values[id], settingPath(where, id))
			}
			instances[key.(string)] = entry
		}
		patch["providerInstances"] = instances
	}
	if value, ok := input["providerInstanceMutation"]; ok {
		shape := storageContracts.Roots["ProviderInstanceMutationWire"]
		m, valid := decodeStoredShape(shape, value, "")
		if !valid {
			return settingShapeError(shape, value, `["providerInstanceMutation"]`)
		}
		input["providerInstanceMutation"] = m
	}
	return nil
}

func (s *Server) patchInstances(raw, patch, mutation object) error {
	stored := asObject(raw["providerInstances"])
	instances, replaced := patch["providerInstances"].(object)
	if !replaced && mutation == nil {
		return nil
	}
	if !replaced {
		instances = maps.Clone(stored)
	}
	if instances == nil {
		instances = object{}
	}
	if mutation != nil {
		id := rawString(mutation, "instanceId")
		switch mutation["operation"] {
		case "remove":
			delete(instances, id)
		case "create", "upsert":
			if _, exists := stored[id]; exists && mutation["operation"] == "create" {
				return &rpcFailure{object{"_tag": "ServerSettingsError", "operation": "create-provider-instance", "settingsPath": s.settingsPath(), "providerInstanceId": id}}
			}
			instances[id] = mutation["instance"]
		}
	}
	if s.policy.modeCeiling() != "" {
		for id, value := range instances {
			entry, old := maps.Clone(asObject(value)), asObject(stored[id])
			instances[id] = entry
			if err := s.restoreManagedInstance(id, entry, old); err != nil {
				return err
			}
			if _, known := policyContract.Drivers[id]; known && old == nil && entry["driver"] == id && len(entry) == 1 {
				delete(instances, id)
			}
		}
	}
	if len(instances) == 0 {
		delete(raw, "providerInstances")
	} else {
		raw["providerInstances"] = instances
	}
	return nil
}

func (s *Server) restoreManagedInstance(id string, entry, old object) error {
	driver := rawString(entry, "driver")
	if driver != rawString(old, "driver") {
		old = nil
	}
	config := maps.Clone(asObject(entry["config"]))
	if config == nil {
		config = object{}
	}
	for _, field := range policyContract.Drivers[driver].CeilingFields {
		locked := false
		if key, ok := strings.CutPrefix(field, "config."); ok {
			next, sent := config[key]
			previous, stored := asObject(old["config"])[key]
			locked = sent && !reflect.DeepEqual(next, previous) && !(key == "serverUrl" && next == "")
			if stored {
				config[key] = previous
			} else {
				delete(config, key)
			}
		} else if field == "environment" {
			before := arrayField(old, field)
			locked = slices.ContainsFunc(arrayField(entry, field), func(value any) bool {
				return !slices.ContainsFunc(before, func(prev any) bool {
					a, b := normalizedVariable(asObject(value)), normalizedVariable(asObject(prev))
					return a["sensitive"] == b["sensitive"] && a["value"] == b["value"] && reflect.DeepEqual(a["secret"], b["secret"])
				})
			})
			if len(before) > 0 {
				entry[field] = before
			} else {
				delete(entry, field)
			}
		}
		if locked {
			return &rpcFailure{object{"_tag": "ServerSettingsError", "settingsPath": s.settingsPath(), "operation": "write-managed-setting", "managedSetting": "providerInstances." + id + "." + field, "managedBy": s.policy.data["organization"]}}
		}
	}
	if len(policyContract.Drivers[driver].CeilingFields) > 0 {
		if len(config) == 0 && old["config"] == nil {
			delete(entry, "config")
		} else {
			entry["config"] = config
		}
	}
	return nil
}
