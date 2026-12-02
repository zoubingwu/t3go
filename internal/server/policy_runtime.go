package server

import (
	"cmp"
	"database/sql"
	"reflect"
	"slices"
	"strings"
)

func (d *policyDocument) modeCeiling() string {
	if d == nil {
		return ""
	}
	return rawString(asObject(d.data["limits"]), "maxRuntimeMode")
}

func modeAbove(mode, ceiling string) bool {
	return ceiling != "" && slices.Index(mcpRuntimeModes, mode) > slices.Index(mcpRuntimeModes, ceiling)
}

func (d *policyDocument) clampMode(mode string) string {
	ceiling := d.modeCeiling()
	if modeAbove(mode, ceiling) {
		return ceiling
	}
	return mode
}

func (d *policyDocument) modeRefusal(mode string, turn bool) string {
	ceiling := d.modeCeiling()
	if !modeAbove(mode, ceiling) {
		return ""
	}
	labels := map[string]string{"approval-required": "Supervised", "auto-accept-edits": "Auto-accept edits", "auto": "Auto", "full-access": "Full access"}
	message := rawString(d.data, "organization") + " limits threads to " + labels[ceiling] + "."
	if turn {
		message += " Switch this thread's mode to continue."
	}
	return message
}

const aboveModeCeiling = "OrchestratorRuntimeModeAboveCeilingError"

func (c sidebarCommand) checkMode(policy *policyDocument, mode string, turn bool) error {
	if detail := policy.modeRefusal(mode, turn); detail != "" {
		return c.failure(namedCause(aboveModeCeiling, detail, nil), detail)
	}
	return nil
}

// Evaluate only work the command actually scheduled. Idle threads above policy can still be managed.
func (c sidebarCommand) checkPlannedModes(tx *sql.Tx, policy *policyDocument, changes []threadChange) error {
	if policy.modeCeiling() == "" {
		return nil
	}
	modes := map[string]string{}
	for _, v := range changes {
		id := v.eventThread(c)
		switch v.kind {
		case "thread.created", "thread.runtime-mode-updated":
			modes[id] = rawString(v.payload, "runtimeMode")
			if err := c.checkMode(policy, modes[id], false); err != nil {
				return err
			}
		case "run.created", "run-attempt.created":
			mode, found := modes[id]
			if !found {
				t, err := threadRow(tx, id)
				if err != nil {
					return err
				}
				mode = rawString(t, "runtimeMode")
				modes[id] = mode
			}
			if err := c.checkMode(policy, mode, true); err != nil {
				return err
			}
		}
	}
	return nil
}

// Apply the policy to a freshly decoded settings object. Preserve the user's values on disk.
func (s *Server) applyModeCeiling(raw object) {
	ceiling := s.policy.modeCeiling()
	if ceiling == "" {
		return
	}
	clamp := func(settings object) {
		if modeAbove(rawString(settings, "defaultRuntimeMode"), ceiling) {
			settings["defaultRuntimeMode"] = ceiling
		}
	}
	if raw["defaultRuntimeMode"] == nil {
		raw["defaultRuntimeMode"] = policyContract.Defaults["defaultRuntimeMode"]
	}
	clamp(raw)
	for _, v := range asObject(raw[projectOverrides]) {
		clamp(asObject(v))
	}
	for id, v := range asObject(raw["providerInstances"]) {
		instance := asObject(v)
		driver, ok := policyContract.Drivers[cmp.Or(rawString(instance, "driver"), id)]
		if !ok {
			continue
		}
		config := asObject(instance["config"])
		for _, field := range driver.CeilingFields {
			if key, ok := strings.CutPrefix(field, "config."); ok {
				delete(config, key)
			} else {
				delete(instance, field)
			}
		}
	}
}

func (s *Server) checkCeilingProviderPatch(raw, patch object) error {
	if s.policy.modeCeiling() == "" {
		return nil
	}
	for id, v := range asObject(patch["providerInstances"]) {
		entry := asObject(v)
		old := asObject(asObject(raw["providerInstances"])[id])
		driver := cmp.Or(rawString(entry, "driver"), rawString(old, "driver"), id)
		for _, field := range policyContract.Drivers[driver].CeilingFields {
			changed := false
			if key, ok := strings.CutPrefix(field, "config."); ok {
				next := asObject(entry["config"])[key]
				changed = next != nil && !reflect.DeepEqual(next, asObject(old["config"])[key]) && !(key == "serverUrl" && next == "")
			} else {
				before := arrayField(old, "environment")
				changed = slices.ContainsFunc(arrayField(entry, "environment"), func(v any) bool {
					return !slices.ContainsFunc(before, func(prev any) bool { return reflect.DeepEqual(v, prev) })
				})
			}
			if changed {
				return &rpcFailure{object{"_tag": "ServerSettingsError", "settingsPath": s.settingsPath(), "operation": "write-managed-setting", "managedSetting": "providerInstances." + id + "." + field, "managedBy": s.policy.data["organization"]}}
			}
		}
	}
	return nil
}
