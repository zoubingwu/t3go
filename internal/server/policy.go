package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
)

func machinePolicyPath() string {
	switch runtime.GOOS {
	case "darwin":
		return "/Library/Application Support/T3Code/policy.json"
	case "windows":
		return `C:\Program Files\T3Code\policy.json`
	default:
		return "/etc/t3code/policy.json"
	}
}

func profilePreferences(raw json.RawMessage) json.RawMessage {
	fields := policyFields(raw)
	if fields == nil && (len(raw) == 0 || raw[0] != '{') {
		return raw
	}
	kept := fields[:0]
	for _, f := range fields {
		if !strings.HasPrefix(f.name, "_") && !strings.HasPrefix(f.name, "Payload") {
			kept = append(kept, f)
		}
	}
	return policyObject(kept)
}

func platformPolicyDocument() (*policyDocument, error) {
	if runtime.GOOS == "windows" {
		return nil, checkRegistryPolicy()
	}
	if runtime.GOOS != "darwin" {
		return nil, nil
	}
	const file = "/Library/Managed Preferences/com.t3tools.t3code.plist"
	if _, err := os.Stat(file); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, &policyFileError{file, "the profile cannot be checked"}
	}
	raw, err := exec.Command("/usr/bin/plutil", "-convert", "json", "-o", "-", file).Output()
	if err != nil {
		return nil, &policyFileError{file, "the profile cannot be read"}
	}
	prefs := profilePreferences(raw)
	fields := policyFields(prefs)
	if len(fields) == 1 && fields[0].name == "Forced" {
		var forced []json.RawMessage
		if json.Unmarshal(fields[0].raw, &forced) == nil && len(forced) == 1 {
			item := policyFields(forced[0])
			if len(item) == 1 && item[0].name == "mcx_preference_settings" {
				prefs = profilePreferences(item[0].raw)
			}
		}
	}
	return parsePolicyDocument(file, prefs)
}

func installedPolicyDocument() (*policyDocument, error) {
	platform, err := platformPolicyDocument()
	if err != nil {
		return nil, err
	}
	path := machinePolicyPath()
	doc, err := loadPolicyDocument(path)
	if errors.Is(err, os.ErrNotExist) {
		return platform, nil
	}
	if err != nil {
		return nil, err
	}
	if platform != nil {
		return nil, &policyFileError{platform.path, fmt.Sprintf("a policy file at %s also exists; deploy the policy one way", path)}
	}
	return doc, nil
}

// Startup accepts a document only when the native server enforces every restriction it specifies.
func (c *Config) LoadManagedPolicy() error {
	doc, err := installedPolicyDocument()
	if err != nil || doc == nil {
		return err
	}
	settings := doc.managedSettings()
	canonicalBackgroundLocked := slices.ContainsFunc(settings, func(entry policySetting) bool {
		return entry.locked && entry.parts[0] == "backgroundActivity"
	})
	for _, entry := range settings {
		if entry.locked && canonicalBackgroundLocked && isBackgroundAlias(entry.path) {
			return &policyFileError{doc.path, "lock backgroundActivity without also locking its legacy alias settings." + entry.path}
		}
		switch entry.parts[0] {
		case "agentFeedback", "cloudSpeechCredentials", "deviceHosts", "easDeviceHosts", "simlockDeviceHosts",
			"enableAgentDeviceAccess", "enableDeviceSupport", "simlockDeviceHostsEnabled", "speechModelId", "speechAcceleration",
			"speechModelUnloadTimeout", "defaultTheme", "defaultThemeSetAt", "defaultAppearance", "defaultAppearanceSetAt",
			"sourceControlHosts", "secretProviders":
			return &policyFileError{doc.path, "this server cannot enforce settings." + entry.path}
		}
	}
	for _, f := range policyFields(doc.limits) {
		if f.name == "providers" {
			limits := asObject(asObject(doc.data["limits"])["providers"])
			if len(asObject(limits["instances"])) == 0 {
				continue
			}
		}
		if f.name != "maxRuntimeMode" && f.name != "telemetry" && f.name != "webhookTasks" && f.name != "worktreeLayoutCommands" && f.name != "clients" && f.name != "connect" {
			return &policyFileError{doc.path, "this server cannot enforce limits." + f.name}
		}
	}
	c.policy = doc
	return nil
}
