package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
)

type keyEntry struct {
	value    json.RawMessage
	rule     keyRule
	resolved resolvedKey
}

func entryForRule(r keyRule) keyEntry {
	b, _ := json.Marshal(r)
	k, _ := r.resolve()
	return keyEntry{b, r, k}
}

var defaultKeyEntries = func() []keyEntry {
	var rules []keyRule
	if err := json.Unmarshal(keybindingFile, &rules); err != nil {
		panic(err)
	}
	entries := make([]keyEntry, len(rules))
	for i, r := range rules {
		entries[i] = entryForRule(r)
	}
	return entries
}()

type keyState struct {
	Keys   []resolvedKey `json:"keybindings"`
	Issues []object      `json:"issues"`
}
type keyConfig struct {
	mu      sync.Mutex
	cached  *keyState
	emitted *keyState
}
type keyFile struct {
	entries []keyEntry
	issues  []object

	exists bool
}

func (s *Server) keyPath() string { return filepath.Join(s.dir, "keybindings.json") }
func (s *Server) keyError(detail string, cause object) error {
	err := object{"_tag": "KeybindingsConfigParseError", "configPath": s.keyPath(), "detail": detail}
	if cause != nil {
		err["cause"] = cause
	}
	return &rpcFailure{err}
}
func (s *Server) readKeys(writable bool) (keyFile, error) {
	var file keyFile
	path := s.keyPath()
	_, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return file, nil
	}
	if err != nil {
		cause := reviewFileCause(err, "access", path)
		cause["cause"] = fileCause(err, "access", path)
		return file, s.keyError("failed to access keybindings config", cause)
	}
	file.exists = true
	raw, err := os.ReadFile(path)
	if err != nil {
		cause := reviewFileCause(err, "readFile", path)
		if writable {
			return file, s.keyError("expected JSON array", namedCause("KeybindingsConfigParseError", "Unable to parse keybindings config at "+path+": failed to read keybindings config", cause))
		}
		return file, s.keyError("failed to read keybindings config", cause)
	}
	var values []json.RawMessage
	b := lenientJSON(raw)
	if err = json.Unmarshal(b, &values); err != nil || values == nil {
		message := "Expected array"
		if !json.Valid(b) {
			message = "Expected a valid JSON string"
		}
		if writable {
			return file, s.keyError("expected JSON array", namedCause("SchemaError", message, nil))
		}
		file.issues = []object{{"kind": "keybindings.malformed-config", "message": "expected JSON array (SchemaError: " + message + ")"}}
		return file, nil
	}
	for i, v := range values {
		var m object
		_ = json.Unmarshal(v, &m)
		r, err := decodeKeyRule(m, "", false)
		if err == nil {
			var k resolvedKey
			if k, err = r.resolve(); err == nil {
				b, _ := json.Marshal(r)
				file.entries = append(file.entries, keyEntry{b, r, k})
				continue
			}
		}
		file.entries = append(file.entries, keyEntry{value: v})
		file.issues = append(file.issues, object{"kind": "keybindings.invalid-entry", "index": i, "message": "SchemaError: " + err.Error()})
	}
	return file, nil
}
func lastKeys[T any](v []T, n int) []T { return v[max(0, len(v)-n):] }
func (f keyFile) state() *keyState {
	custom := make([]resolvedKey, 0, len(f.entries))
	for _, e := range f.entries {
		if e.resolved.Command != "" {
			custom = append(custom, e.resolved)
		}
	}
	custom = lastKeys(custom, maxKeybindings)
	seen := map[string]bool{}
	for _, r := range custom {
		seen[r.Command] = true
	}
	keys := make([]resolvedKey, 0, len(defaultKeyEntries)+len(custom))
	for _, r := range defaultKeyEntries {
		if !seen[r.rule.Command] {
			keys = append(keys, r.resolved)
		}
	}
	issues := f.issues
	if issues == nil {
		issues = []object{}
	}
	return &keyState{lastKeys(append(keys, custom...), maxKeybindings), issues}
}
func (s *Server) keySnapshot() (*keyState, error) {
	s.keys.mu.Lock()
	defer s.keys.mu.Unlock()
	if s.keys.cached != nil {
		return s.keys.cached, nil
	}
	f, err := s.readKeys(false)
	if err != nil {
		return nil, err
	}
	s.keys.cached = f.state()
	return s.keys.cached, nil
}
func (s *Server) reloadKeys(force bool) (*keyState, error) {
	f, err := s.readKeys(false)
	if err != nil {
		s.keys.cached = nil
		return nil, err
	}
	next := f.state()
	if force || !reflect.DeepEqual(s.keys.emitted, next) {
		s.keys.emitted = next
		s.publishConfig(object{"version": 1, "type": "keybindingsUpdated", "payload": next})
	}
	s.keys.cached = next
	return next, nil
}

type keyEdit struct {
	rule    keyRule
	replace *keyRule
}

func parseKeyEdit(p object, upsert bool) (keyEdit, error) {
	r, err := decodeKeyRule(p, "", true)
	edit := keyEdit{rule: r}
	if err == nil && upsert && p["replace"] != nil {
		m := asObject(p["replace"])
		if m == nil {
			return edit, errors.New("Expected object | null\n  at [\"replace\"]")
		}
		target, e := decodeKeyRule(m, "[\"replace\"]", true)
		edit.replace, err = &target, e
	}
	return edit, err
}
func (s *Server) editKeys(edit keyEdit, upsert bool) (*keyState, error) {
	s.keys.mu.Lock()
	defer s.keys.mu.Unlock()
	f, err := s.readKeys(true)
	if err != nil {
		return nil, err
	}
	r := edit.rule
	id, prev := r.identity(), keyRule{}
	if edit.replace != nil {
		prev = edit.replace.identity()
	}
	var retained []keyEntry
	hasCommand := false
	for _, e := range f.entries {
		if e.rule.Command != "" {
			hasCommand = hasCommand || e.rule.Command == r.Command
			if eid := e.rule.identity(); eid == id || eid == prev {
				continue
			}
		}
		retained = append(retained, e)
	}
	if upsert {
		inherited := []keyEntry{}
		replacesDefault := edit.replace == nil || edit.replace.Command == r.Command && slices.ContainsFunc(defaultKeyEntries, func(e keyEntry) bool { return e.rule.identity() == prev })
		if _, err := r.resolve(); err == nil && !hasCommand && replacesDefault {
			visible := f.state().Keys
			for _, e := range defaultKeyEntries {
				if e.rule.Command != r.Command {
					continue
				}
				if eid := e.rule.identity(); eid != id && eid != prev && slices.ContainsFunc(visible, func(k resolvedKey) bool { return reflect.DeepEqual(k, e.resolved) }) {
					inherited = append(inherited, e)
				}
			}
		}
		if len(inherited) > 0 && len(retained)+len(inherited) >= maxKeybindings {
			return nil, s.keyError("Not enough room to save this shortcut and its inherited shortcuts.", nil)
		}
		retained = append(inherited, lastKeys(retained, maxKeybindings-1)...)
		retained = append(retained, entryForRule(r))
	}
	if err = s.writeKeys(retained); err != nil {
		return nil, err
	}
	return s.reloadKeys(true)
}

func (s *Server) writeKeys(entries []keyEntry) error {
	items := make([]string, len(entries))
	for i, e := range entries {
		v, err := legacyJSONStringify(e.value)
		if err != nil {
			return err
		}
		items[i] = v
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, []byte("["+strings.Join(items, ",")+"]"), "", "  "); err != nil {
		return err
	}
	pretty.WriteByte('\n')
	if err := writeConfigFileAtomically(s.keyPath(), pretty.Bytes()); err != nil {
		return s.keyError("failed to write keybindings config", configWriteCause(err, s.keyPath()))
	}
	return nil
}
func (s *Server) initKeys() error {
	const lateID = "composer.sendBackground:mod+enter"
	marker := filepath.Join(s.dir, "keybindings-migrations")
	b, _ := os.ReadFile(marker)
	ids := []string{}
	for _, id := range strings.Split(string(b), "\n") {
		if id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	pending := !slices.Contains(ids, lateID)
	f, err := s.readKeys(false)
	if err != nil {
		return err
	}
	var backfill []keyEntry
	if !f.exists {
		backfill = defaultKeyEntries
	} else if len(f.issues) > 0 {
		s.keys.cached = f.state()
		s.keys.emitted = s.keys.cached
		return nil
	} else {
		commands := map[string]bool{}
		type context struct {
			key  keyShortcut
			when string
		}
		contexts := map[context]bool{}
		identities := map[keyRule]bool{}
		for _, e := range f.entries {
			commands[e.rule.Command] = true
			contexts[context{e.resolved.Shortcut, e.rule.When}] = true
			identities[e.rule.identity()] = true
		}
		for _, e := range defaultKeyEntries {
			if !commands[e.rule.Command] && !contexts[context{e.resolved.Shortcut, e.rule.When}] {
				backfill = append(backfill, e)
			}
		}
		late := keyRule{"mod+enter", "composer.sendBackground", "composerFocus && draftThreadRoute"}
		alongside, disabled := late, late
		alongside.Key = "mod+alt+enter"
		disabled.When = "false"
		shortcut, _ := parseShortcut(late.Key)
		slots := max(0, maxKeybindings-len(f.entries))
		if pending && identities[alongside.identity()] && !identities[disabled.identity()] && !contexts[context{shortcut, late.When}] {
			// A full file can make space on a later launch.
			if len(backfill) >= slots {
				pending = false
			}
			backfill = append(backfill, entryForRule(late))
		}
		backfill = backfill[:min(len(backfill), slots)]
	}
	if len(backfill) > 0 {
		entries := append(slices.Clone(backfill), f.entries...)
		if err := s.writeKeys(entries); err != nil {
			return err
		}
		f.entries = entries
	}
	if pending {
		ids = append(ids, lateID)
		if err := writeConfigFileAtomically(marker, []byte(strings.Join(ids, "\n")+"\n")); err != nil {
			return s.keyError("failed to record keybinding migrations", configWriteCause(err, marker))
		}
	}
	s.keys.cached = f.state()
	s.keys.emitted = s.keys.cached
	return nil
}
