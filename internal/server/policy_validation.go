package server

import (
	"encoding/json"
	"errors"
	"fmt"
	weburl "github.com/nationallibraryofnorway/whatwg-url/url"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
	"golang.org/x/text/unicode/norm"
	"maps"
	"reflect"
	"runtime"
	"slices"
	"strings"
)

type policySetting struct {
	path   string
	parts  []string
	value  any
	locked bool
}

func policyGet(tree object, parts []string) (any, bool) {
	var v any = tree
	for _, p := range parts {
		var ok bool
		if v, ok = asObject(v)[p]; !ok {
			return nil, false
		}
	}
	return v, true
}

func policySet(tree object, parts []string, value any) object {
	copy := maps.Clone(tree)
	if copy == nil {
		copy = object{}
	}
	if len(parts) == 1 {
		copy[parts[0]] = value
	} else {
		copy[parts[0]] = policySet(asObject(copy[parts[0]]), parts[1:], value)
	}
	return copy
}

func policyAddsKeys(existing, value any) bool {
	current := asObject(existing)
	if current == nil {
		return false
	}
	for k, v := range asObject(value) {
		if before, ok := current[k]; !ok || policyAddsKeys(before, v) {
			return true
		}
	}
	return false
}

func policySettingPath(path string) ([]string, error) {
	parts := strings.Split(path, ".")
	if slices.Contains(parts, "") {
		return nil, fmt.Errorf(`"%s" is not a settings path`, path)
	}
	fields := storageContracts.Nodes[storageContracts.Roots["ServerSettings"]].Fields
	_, ok := fields[parts[0]]
	if !ok || parts[0] == projectOverrides || projectMirrors[parts[0]] != "" {
		return nil, fmt.Errorf(`"%s" is not a setting this version can manage`, path)
	}
	switch parts[0] {
	case "observability":
		return nil, fmt.Errorf(`"%s" is resolved at startup from each user's environment, settings file and desktop bootstrap input, which a policy cannot override`, path)
	case "compactIdleThreads":
		return nil, errors.New(`"compactIdleThreads" follows "idleCompaction"; manage "idleCompaction" instead`)
	}
	return parts, nil
}

func validatePolicyLocks(locks []policySetting) error {
	cleanup := slices.ContainsFunc(locks, func(s policySetting) bool { return s.path == "worktreeCleanup" })
	for _, s := range locks {
		if !cleanup && (strings.HasPrefix(s.path, "storageCleanup.worktree") || strings.HasPrefix("storageCleanup.worktree", s.path+".")) {
			return fmt.Errorf(`"%s" can be overridden by "worktreeCleanup"; lock "worktreeCleanup" too`, s.path)
		}
		if s.parts[0] == "providerInstances" && len(s.parts) > 2 {
			return fmt.Errorf(`"%s" is one field of a provider instance whose fields override each other; lock "providerInstances.%s" as a whole, or pin fields with limits.providers.instances`, s.path, s.parts[1])
		}
	}
	return nil
}

func (d *policyDocument) validateSettings() error {
	var open, locks []policySetting
	for _, f := range d.settings {
		parts, err := policySettingPath(f.name)
		if err != nil {
			return err
		}
		attrs := asObject(asObject(d.data["settings"])[f.name])
		s := policySetting{path: f.name, parts: parts, value: attrs["value"], locked: attrs["locked"] == true}
		if s.locked {
			locks = append(locks, s)
		} else {
			open = append(open, s)
		}
	}
	if err := validatePolicyLocks(locks); err != nil {
		return err
	}
	entries := slices.Concat(open, locks)
	if len(entries) == 0 {
		return nil
	}
	base := policyContract.Defaults
	applied := base
	fields := storageContracts.Nodes[storageContracts.Roots["ServerSettings"]].Fields
	for _, s := range entries {
		head := s.parts[0]
		for i := 1; i < len(s.parts); i++ {
			nullable := policySet(base, s.parts[:i], nil)
			if _, ok := decodeStoredShape(fields[head], nullable[head], head); ok {
				return fmt.Errorf(`"%s" is inside a setting that can be empty; manage "%s" as a whole`, s.path, head)
			}
		}
		applied = policySet(applied, s.parts, s.value)
	}
	decoded := object{}
	for _, s := range entries {
		head := s.parts[0]
		if _, ok := decoded[head]; ok {
			continue
		}
		v, ok := decodeStoredShape(fields[head], applied[head], head)
		if !ok || !validPolicySettingValue(head, v) {
			return errors.New("a managed setting has a value of the wrong type")
		}
		if keyShape, has := policyContract.RecordKeys[head]; has && asObject(v) != nil {
			canonical := object{}
			for k, value := range asObject(v) {
				name, valid := decodeStoredShape(keyShape, k, "")
				if !valid {
					return errors.New("a managed setting has a value of the wrong type")
				}
				canonical[name.(string)] = value
			}
			v = canonical
		}
		decoded[head] = v
	}
	for _, s := range entries {
		v, ok := policyGet(decoded, s.parts)
		if !ok || !reflect.DeepEqual(s.value, v) {
			return fmt.Errorf(`"%s" is not a setting this version can manage, or its value is invalid`, s.path)
		}
	}
	if policyHasCredential(decoded) {
		return errors.New("a managed setting holds a credential, which every user can read in the policy; deploy credentials another way")
	}
	for _, s := range open {
		v, ok := policyGet(base, s.parts)
		if !ok && len(s.parts) > 1 || policyAddsKeys(v, s.value) {
			return fmt.Errorf(`"%s" adds entries users could not remove; lock it instead`, s.path)
		}
	}
	if ceiling := rawString(asObject(d.data["limits"]), "maxRuntimeMode"); ceiling != "" {
		modes := []string{"approval-required", "auto-accept-edits", "auto", "full-access"}
		if slices.Index(modes, rawString(decoded, "defaultRuntimeMode")) > slices.Index(modes, ceiling) {
			return errors.New(`"defaultRuntimeMode" is above "limits.maxRuntimeMode"`)
		}
	}
	return nil
}

func containsPolicySecret(doc object, keys []string) bool {
	isSecret := func(v any) bool { s, ok := v.(string); return ok && s != "" && s != "••••••" }
	for _, key := range keys {
		value := doc[key]
		if isSecret(value) {
			return true
		}
		values := asObject(value)
		if _, ok := decodeStoredShape(storageContracts.Roots["SecretReference"], values, ""); ok {
			continue
		}
		for _, v := range values {
			if isSecret(v) {
				return true
			}
		}
	}
	return false
}

func policyHasCredential(settings object) bool {
	s := policyContract.Secrets
	for _, v := range asObject(settings["providerInstances"]) {
		instance := asObject(v)
		if containsPolicySecret(asObject(instance["config"]), s.Providers[rawString(instance, "driver")]) {
			return true
		}
		for _, env := range arrayField(instance, "environment") {
			e := asObject(env)
			if e["sensitive"] == true && e["valueRedacted"] != true && rawString(e, "value") != "" {
				return true
			}
		}
	}
	for host, v := range asObject(settings["sourceControlHosts"]) {
		if containsPolicySecret(asObject(v), s.Hosts[host]) {
			return true
		}
	}
	for name, keys := range map[string][]string{"usageLimitSources": s.UsageLimitSources, "textGenerators": s.TextGenerators} {
		for _, v := range asObject(settings[name]) {
			if containsPolicySecret(asObject(v), keys) {
				return true
			}
		}
	}
	for name, keys := range map[string][]string{"easDeviceHosts": s.EasDeviceHosts, "simlockDeviceHosts": s.SimlockDeviceHosts} {
		for _, v := range arrayField(settings, name) {
			if containsPolicySecret(asObject(v), keys) {
				return true
			}
		}
	}
	return containsPolicySecret(asObject(settings["cloudSpeechCredentials"]), s.CloudSpeechCredentials)
}

func (d *policyDocument) validateProviders() error {
	limits := asObject(asObject(d.data["limits"])["providers"])
	for _, v := range arrayField(limits, "allowedDrivers") {
		if _, ok := policyContract.Drivers[v.(string)]; !ok {
			return fmt.Errorf(`"%s" in allowedDrivers is not a known provider`, v)
		}
	}
	var raw struct {
		Providers struct{ Instances json.RawMessage }
	}
	if len(d.limits) > 0 {
		if err := json.Unmarshal(d.limits, &raw); err != nil {
			return err
		}
	}
	for _, f := range policyFields(raw.Providers.Instances) {
		driver, ok := policyContract.Drivers[f.name]
		if !ok {
			return fmt.Errorf(`"%s" in instances is not a known provider`, f.name)
		}
		instance := asObject(asObject(limits["instances"])[f.name])
		for _, pin := range []string{"binaryPath", "launchArgs"} {
			if _, ok := instance[pin]; ok && !slices.Contains(driver.Pins, pin) {
				return fmt.Errorf("the %s provider has no %s setting", driver.Label, pin)
			}
		}
		names := map[string]bool{}
		for _, v := range arrayField(instance, "environment") {
			name := rawString(asObject(v), "name")
			if runtime.GOOS == "windows" {
				name = strings.ToUpper(name)
			}
			if names[name] {
				return fmt.Errorf("instances.%s.environment repeats a variable", f.name)
			}
			names[name] = true
		}
	}
	return nil
}

// These cross-field constraints also run during the upstream ServerSettings round trip.
func validPolicySettingValue(key string, value any) bool {
	switch key {
	case "deviceHosts", "easDeviceHosts", "simlockDeviceHosts":
		seen := map[string]bool{}
		list, _ := value.([]any)
		for _, v := range list {
			host := asObject(v)
			id := rawString(host, "id")
			if id == "local" || seen[id] {
				return false
			}
			seen[id] = true
			if key == "easDeviceHosts" {
				idle, _ := host["idleMinutes"].(float64)
				maximum, _ := host["maxSessionMinutes"].(float64)
				if idle >= maximum {
					return false
				}
			}
		}
	case "speechProjectCustomWords":
		seen := map[string]bool{}
		lower := cases.Lower(language.Und)
		list, _ := value.([]any)
		for _, v := range list {
			entry := asObject(v)
			for _, term := range append(slices.Clone(arrayField(entry, "aliases")), entry["term"]) {
				word := lower.String(norm.NFC.String(strings.Trim(term.(string), jsWhitespace)))
				if word == "" || seen[word] {
					return false
				}
				seen[word] = true
			}
		}
	case "textGenerators":
		for _, g := range asObject(value) {
			u, err := weburl.Parse(rawString(asObject(g), "baseUrl"))
			if err != nil || u.Scheme() != "http" && u.Scheme() != "https" || u.Username() != "" || u.Password() != "" || u.Search() != "" || u.Hash() != "" {
				return false
			}
		}
	}
	return true
}
