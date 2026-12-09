package server

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/google/uuid"
)

const secretMarker = "••••••"

func githubSecretPrefix(field string) string {
	encode := base64.RawURLEncoding.EncodeToString
	return "source-control-" + encode([]byte("github")) + "-" + encode([]byte(field))
}

func githubTokenSlot(host string) string {
	return githubSecretPrefix("tokens") + "-" + base64.RawURLEncoding.EncodeToString([]byte(host))
}

func githubHostSettings(raw object) object {
	if fields := asObject(asObject(raw["sourceControlHosts"])["github"]); fields != nil {
		return fields
	}
	return asObject(raw["github"])
}

func secretReference(v any) bool {
	if _, ok := asObject(v)["reference"]; !ok {
		return false
	}
	_, ok := decodeStoredShape(storageContracts.Roots["SecretReference"], v, "")
	return ok
}

func hostTokens(v object) object {
	m := object{}
	for _, k := range slices.Sorted(maps.Keys(v)) {
		m[strings.ToLower(strings.Trim(k, jsWhitespace))] = v[k]
	}
	return m
}

// Object entries are applied in wire order when differently cased names address the same host.
func orderedGithubFields(fields object, raw func() json.RawMessage) object {
	out := fields
	for _, field := range []string{"tokens", "signIns"} {
		values := asObject(fields[field])
		if len(values) < 2 || len(hostTokens(values)) == len(values) {
			continue
		}
		dec := json.NewDecoder(bytes.NewReader(rawObjectField(raw(), field)))
		if _, err := dec.Token(); err != nil {
			continue
		}
		ordered := object{}
		for dec.More() {
			name, err := dec.Token()
			if err != nil {
				break
			}
			var value any
			if err := dec.Decode(&value); err != nil {
				break
			}
			key := strings.ToLower(strings.Trim(name.(string), jsWhitespace))
			ordered[key] = value
		}
		out = maps.Clone(out)
		out[field] = ordered
	}
	return out
}

// The server stores each token and serialized app session separately, including legacy scalar fields.
func mapGithubSecrets(fields object, visit func(string, any) any) object {
	out := maps.Clone(fields)
	for _, field := range []string{"tokens", "signIns"} {
		v, ok := fields[field]
		if !ok {
			continue
		}
		prefix := githubSecretPrefix(field)
		if _, literal := v.(string); literal || secretReference(v) {
			out[field] = visit(prefix, v)
			continue
		}
		m := hostTokens(asObject(v))
		for _, host := range slices.Sorted(maps.Keys(m)) {
			val := m[host]
			if _, literal := val.(string); !literal && !secretReference(val) {
				delete(m, host)
				continue
			}
			slot := prefix + "-" + base64.RawURLEncoding.EncodeToString([]byte(host))
			m[host] = visit(slot, val)
		}
		out[field] = m
	}
	return out
}

func patchSourceControlSettings(raw object, patch object) error {
	for kind := range patch {
		if kind != "github" && kind != "gitlab" {
			return fmt.Errorf("unsupported source control host: %s", kind)
		}
	}
	if fields := asObject(patch["gitlab"]); fields != nil {
		hosts := asObject(raw["sourceControlHosts"])
		if hosts == nil {
			hosts = object{}
			raw["sourceControlHosts"] = hosts
		}
		next := object{}
		maps.Copy(next, asObject(hosts["gitlab"]))
		maps.Copy(next, fields)
		hosts["gitlab"] = next
	}
	fields := asObject(patch["github"])
	if fields == nil {
		return nil
	}
	current := githubHostSettings(raw)
	next := maps.Clone(current)
	if next == nil {
		next = object{}
	}
	maps.Copy(next, fields)
	if tokens := asObject(fields["tokens"]); len(tokens) > 0 {
		m := hostTokens(asObject(current["tokens"]))
		maps.Copy(m, hostTokens(tokens))
		next["tokens"] = m
	}
	hosts := asObject(raw["sourceControlHosts"])
	if hosts == nil {
		hosts = object{}
		raw["sourceControlHosts"] = hosts
	}
	hosts["github"] = next
	return nil
}

func (s *Server) slotPath(name string) string { return filepath.Join(s.dir, "secrets", name+".bin") }

func (s *Server) slotError(name, op string, err error) error {
	kind, verb, method, syscall := "SecretStoreReadError", "read", "readFile", "read"
	switch op {
	case "write-secret":
		kind, verb, method, syscall = "SecretStorePersistError", "persist", "writeFile", "open"
	case "remove-secret", "remove-stale-secret":
		kind, verb, method, syscall = "SecretStoreRemoveError", "remove", "remove", "unlink"
	}
	path := s.slotPath(name)
	if op == "write-secret" {
		var pe *os.PathError
		if errors.As(err, &pe) {
			path = pe.Path
		}
	}
	cause := namedCause(kind, "Failed to "+verb+" secret "+name+".", clonePathCause(err, method, syscall, path))
	return &rpcFailure{object{"_tag": "ServerSettingsError", "settingsPath": s.settingsPath(), "operation": op, "providerInstanceId": nil, "environmentVariable": nil, "cause": cause}}
}

func (s *Server) readSlot(name string) ([]byte, error) {
	b, e := os.ReadFile(s.slotPath(name))
	if errors.Is(e, os.ErrNotExist) {
		return nil, nil
	}
	if e != nil {
		return nil, s.slotError(name, "read-secret", e)
	}
	return b, nil
}

func (s *Server) setSlot(name string, data []byte) error {
	if data != nil {
		target := s.slotPath(name)
		temp := target + "." + uuid.NewString() + ".tmp"
		f, err := os.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		defer os.Remove(temp)
		if _, err = f.Write(data); err == nil {
			err = f.Chmod(0600)
		}
		closeErr := f.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
		return os.Rename(temp, target)
	}
	e := os.Remove(s.slotPath(name))
	if errors.Is(e, os.ErrNotExist) {
		return nil
	}
	return e
}

// A legacy client sees markers for references too. The published configuration contains only
// markers and references, so a subscriber can safely hold its own immutable snapshot.
func (s *Server) visibleGithubSettings(fields object) (object, error) {
	var err error
	result := mapGithubSecrets(fields, s.clientSecretReader(&err))
	return result, err
}

func (s *Server) clientSecretReader(readErr *error) func(string, any) any {
	return func(slot string, value any) any {
		key, literal := value.(string)
		if !literal {
			return value
		}
		if key == secretMarker {
			b, err := s.readSlot(slot)
			if err != nil {
				*readErr = err
			}
			key = string(b)
		}
		if key == "" {
			return ""
		}
		return secretMarker
	}
}

func (c *socket) clientSettings(settings object) object {
	if settings == nil {
		return settings
	}
	out := maps.Clone(settings)
	if !c.httpUsageLimitSources {
		entries := maps.Clone(asObject(settings["usageLimitSources"]))
		maps.DeleteFunc(entries, func(_ string, v any) bool { return asObject(v)["kind"] != "cliproxy" })
		out["usageLimitSources"] = entries
	}
	if c.secretReferences {
		return out
	}
	legacy := func(_ string, value any) any {
		if secretReference(value) {
			return secretMarker
		}
		return value
	}
	if fields := githubHostSettings(settings); fields != nil {
		hosts := maps.Clone(asObject(settings["sourceControlHosts"]))
		hosts["github"] = mapGithubSecrets(fields, legacy)
		out["sourceControlHosts"] = hosts
	}
	if entries := asObject(out["usageLimitSources"]); len(entries) > 0 {
		out["usageLimitSources"] = mapUsageLimitKeys(entries, legacy)
	}
	if entries := asObject(settings["textGenerators"]); len(entries) > 0 {
		out["textGenerators"] = mapGeneratorKeys(entries, legacy)
	}
	if entries := asObject(settings["providerInstances"]); len(entries) > 0 {
		instances := object{}
		for id, value := range entries {
			instances[id] = mapProviderFields(id, asObject(value), legacy)
		}
		out["providerInstances"] = instances
	}
	return out
}

type settingsSlotChange struct {
	instance, variable string
	value              []byte
	op                 string
}

// Imports run on load. A failed copy leaves the original slot available for retry.
func (s *Server) copyLegacyGithubTokens(legacy object) ([]string, error) {
	var obsolete []string
	for host, v := range hostTokens(asObject(legacy["tokens"])) {
		if v != secretMarker {
			continue
		}
		old := "github-token-" + base64.RawURLEncoding.EncodeToString([]byte(host))
		b, e := s.readSlot(old)
		if e != nil {
			return nil, e
		}
		if b != nil {
			name := githubTokenSlot(host)
			if e = s.setSlot(name, b); e != nil {
				return nil, s.slotError(name, "write-secret", e)
			}
		}
		obsolete = append(obsolete, old)
	}
	return obsolete, nil
}

func (s *Server) migrateGithubSettings(raw object, write bool, updating bool) error {
	s.hostFiles.Lock()
	defer s.hostFiles.Unlock()
	hosts := asObject(raw["sourceControlHosts"])
	fields := asObject(hosts["github"])
	var obsolete []string
	if legacy := asObject(raw["github"]); legacy != nil {
		if fields == nil {
			var err error
			obsolete, err = s.copyLegacyGithubTokens(legacy)
			if err != nil {
				if updating {
					return err
				}
				if write {
					return s.writeSettings(raw)
				}
				return nil
			}
			fields = legacy
		}
		delete(raw, "github")
		write = true
	}
	migrateKey := func(slot string, v any) any {
		if t, ok := v.(string); ok && t != "" && t != secretMarker && s.setSlot(slot, []byte(t)) == nil {
			write = true
			return secretMarker
		}
		return v
	}
	canonical := mapGithubSecrets(fields, migrateKey)
	if entries := asObject(raw["textGenerators"]); len(entries) > 0 {
		raw["textGenerators"] = mapGeneratorKeys(entries, migrateKey)
	}
	if !write {
		return nil
	}
	if canonical != nil {
		if hosts == nil {
			hosts = object{}
			raw["sourceControlHosts"] = hosts
		}
		hosts["github"] = canonical
	}
	if err := s.writeSettings(raw); err != nil {
		return err
	}
	for _, name := range obsolete {
		_ = s.setSlot(name, nil)
	}
	return nil
}

func (s *Server) persistSettings(raw, beforeTools, before, beforeInstances, beforeGenerators, beforeSecretProviders, beforeUsageLimits object) error {
	s.hostFiles.Lock()
	defer s.hostFiles.Unlock()
	fields := githubHostSettings(raw)
	replaced := map[string]any{}
	remember := func(slot string, v any) any { replaced[slot] = v; return v }
	mapGithubSecrets(before, remember)
	mapGeneratorKeys(beforeGenerators, remember)
	mapUsageLimitKeys(beforeUsageLimits, remember)
	changes := map[string]settingsSlotChange{}
	if err := s.planMcpSecrets(beforeTools, raw, changes); err != nil {
		return err
	}
	prepareInstanceSecrets(raw, beforeInstances, changes)
	canonicalKey := func(slot string, v any) any {
		old := replaced[slot]
		delete(replaced, slot)
		if v == secretMarker && secretReference(old) {
			return old
		}
		switch t := v.(type) {
		case string:
			if t == secretMarker {
				if prev, ok := old.(string); ok && prev != "" && prev != secretMarker {
					changes[slot] = settingsSlotChange{value: []byte(prev), op: "write-secret"}
				}
				return t
			}
			if t != "" {
				changes[slot] = settingsSlotChange{value: []byte(t), op: "write-secret"}
				return secretMarker
			}
			changes[slot] = settingsSlotChange{value: nil, op: "remove-secret"}
		default:
			if _, literal := old.(string); literal {
				changes[slot] = settingsSlotChange{value: nil, op: "remove-stale-secret"}
			}
		}
		return v
	}
	canonical := mapGithubSecrets(fields, canonicalKey)
	if generators := asObject(raw["textGenerators"]); len(generators) > 0 {
		raw["textGenerators"] = mapGeneratorKeys(generators, canonicalKey)
	}
	if entries := asObject(raw["usageLimitSources"]); len(entries) > 0 {
		raw["usageLimitSources"] = mapUsageLimitKeys(entries, canonicalKey)
	}
	for slot, old := range replaced {
		if _, ok := old.(string); ok {
			changes[slot] = settingsSlotChange{value: nil, op: "remove-stale-secret"}
		}
	}
	if fields != nil {
		hosts := asObject(raw["sourceControlHosts"])
		if hosts == nil {
			hosts = object{}
			raw["sourceControlHosts"] = hosts
		}
		hosts["github"] = canonical
	}
	delete(raw, "github")
	clearRemovedSecretReferences(raw, beforeSecretProviders)
	return s.commitSettingsFiles(raw, changes)
}

func (s *Server) commitSettingsFiles(raw object, changes map[string]settingsSlotChange) (err error) {
	type undo struct {
		name     string
		previous []byte
	}
	var applied []undo
	defer func() {
		if err == nil {
			return
		}
		for _, u := range slices.Backward(applied) {
			if e := s.setSlot(u.name, u.previous); e != nil {
				err = errors.Join(err, e)
			}
		}
	}()
	for _, name := range slices.Sorted(maps.Keys(changes)) {
		change := changes[name]
		old, e := s.readSlot(name)
		if e != nil {
			return change.failure(e)
		}
		if old == nil && change.value == nil {
			continue
		}
		if e = s.setSlot(name, change.value); e != nil {
			return change.failure(s.slotError(name, change.op, e))
		}
		applied = append(applied, undo{name, old})
	}
	if _, e := s.visibleGithubSettings(githubHostSettings(raw)); e != nil {
		return e
	}
	if _, e := s.instanceSettings(asObject(raw["providerInstances"]), true); e != nil {
		return e
	}
	if _, e := s.visibleGenerators(asObject(raw["textGenerators"])); e != nil {
		return e
	}
	if e := s.writeSettings(raw); e != nil {
		return &rpcFailure{object{"_tag": "ServerSettingsError", "settingsPath": s.settingsPath(), "operation": "write-file", "cause": configWriteCause(e, s.settingsPath())}}
	}
	return nil
}

func hostPatchDefect(patch object) string {
	v, present := patch["sourceControlHosts"]
	if !present {
		return ""
	}
	path := settingPath(`["patch"]`, "sourceControlHosts")
	hosts := asObject(v)
	if hosts == nil {
		return "Expected object\n  at " + path
	}
	for _, kind := range slices.Sorted(maps.Keys(hosts)) {
		if asObject(hosts[kind]) == nil {
			return "Expected object\n  at " + settingPath(path, kind)
		}
	}
	return ""
}
