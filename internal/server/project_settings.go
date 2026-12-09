package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

const projectOverrides = "projectSettingsOverrides"

var projectMirrors = map[string]string{
	"projectAutoPullOverrides":           "defaultAutoPull",
	"projectScriptOverrides":             "defaultProjectScripts",
	"projectAgentBrowserAccessOverrides": "enableAgentBrowserAccess",
}

func asObject(v any) object {
	m, _ := v.(object)
	return m
}
func projectSettingFields() map[string]int {
	return storageContracts.Nodes[storageContracts.Roots["ProjectSettingsOverrides"]].Fields
}
func settingPath(path, key string) string {
	b, _ := json.Marshal(key)
	return path + "[" + string(b) + "]"
}

type shapeErrorFormat struct{ undefinedLabel string }

func shapeLabel(id int) string { return (shapeErrorFormat{}).label(id) }

func (f shapeErrorFormat) label(id int) string {
	n := storageContracts.Nodes[id]
	switch n.Type {
	case "Objects":
		return "object"
	case "Arrays":
		return "array"
	case "DateTime":
		return "string"
	case "DurationMillis":
		return `number | "Infinity" | "-Infinity" | "NaN"`
	case "Literal":
		return jsonValue(n.Value)
	case "Union":
		var labels []string
		for _, child := range n.Members {
			if label := f.label(child); label != "" {
				labels = append(labels, label)
			}
		}
		return strings.Join(labels, " | ")
	case "Undefined":
		return f.undefinedLabel
	default:
		return strings.ToLower(n.Type)
	}
}

func stringLiteralUnion(id int) bool {
	for _, child := range storageContracts.Nodes[id].Members {
		node := storageContracts.Nodes[child]
		if _, ok := node.Value.(string); node.Type != "Literal" || !ok {
			return false
		}
	}
	return true
}

func settingShapeError(id int, v any, path string) error {
	return (shapeErrorFormat{}).failure(id, v, path)
}

func (f shapeErrorFormat) failure(id int, v any, path string) error {
	n := storageContracts.Nodes[id]
	expected := f.label(id)
	switch n.Type {
	case "DurationMillis":
		if _, isString := v.(string); isString {
			expected = `"Infinity" | "-Infinity" | "NaN"`
		}
	case "Objects":
		if m, ok := v.(object); ok {
			for _, k := range n.Order {
				v, present := m[k]
				if !present {
					if slices.Contains(n.Required, k) {
						return fmt.Errorf("Missing key\n  at %s", settingPath(path, k))
					}
					continue
				}
				if _, valid := decodeStoredShape(n.Fields[k], v, k); !valid {
					return f.failure(n.Fields[k], v, settingPath(path, k))
				}
			}
			if n.Index != nil {
				for _, k := range slices.Sorted(maps.Keys(m)) {
					if _, known := n.Fields[k]; known {
						continue
					}
					if _, valid := decodeStoredShape(*n.Index, m[k], k); !valid {
						return f.failure(*n.Index, m[k], settingPath(path, k))
					}
				}
			}
		}
	case "Arrays":
		if a, ok := v.([]any); ok {
			if len(a) < n.MinLength {
				expected = fmt.Sprintf("a value with a length of at least %d", n.MinLength)
			}
			if n.MaxLength > 0 && len(a) > n.MaxLength {
				expected = fmt.Sprintf("a value with a length of at most %d", n.MaxLength)
			}
			for i, v := range a {
				if _, valid := decodeStoredShape(n.Item, v, ""); !valid {
					return f.failure(n.Item, v, path+"["+strconv.Itoa(i)+"]")
				}
			}
		}
	case "DateTime":
		if _, ok := v.(string); ok {
			expected = "a valid UTC DateTime string"
		}
	case "Number":
		if x, ok := v.(float64); ok {
			switch {
			case n.Integer && !safeInteger(x):
				expected = "an integer"
			case len(n.Bounds) > 0:
				for _, bound := range n.Bounds {
					if bound.Minimum != nil && x < *bound.Minimum || bound.Maximum != nil && x > *bound.Maximum {
						expected = bound.Expected
						break
					}
				}
			case n.Minimum != nil && n.Maximum != nil:
				expected = fmt.Sprintf("a value between %g and %g", *n.Minimum, *n.Maximum)
			case n.Minimum != nil:
				expected = fmt.Sprintf("a value greater than or equal to %g", *n.Minimum)
			case n.Maximum != nil:
				expected = fmt.Sprintf("a value less than or equal to %g", *n.Maximum)
			}
		}
	case "String":
		if val, ok := v.(string); ok && slices.Contains(n.ExcludedTypenames, val) {
			names := make([]string, 0, len(n.ExcludedTypenames))
			for _, name := range n.ExcludedTypenames {
				names = append(names, jsonValue(name))
			}
			expected = "a __typename other than " + strings.Join(names, ", ")
		} else if val, ok := v.(string); ok && n.EncodedMaxLength > 0 && jsLength(val) > n.EncodedMaxLength {
			expected = fmt.Sprintf("a value with a length of at most %d", n.EncodedMaxLength)
		} else if val, ok := v.(string); ok && n.MaxLength > 0 && jsLength(val) > n.MaxLength && (!n.Trim || jsLength(strings.Trim(val, jsWhitespace)) > n.MaxLength) {
			expected = fmt.Sprintf("a value with a length of at most %d", n.MaxLength)
		} else if val, ok := v.(string); ok && n.Pattern != "" && (n.MinLength == 0 || strings.Trim(val, jsWhitespace) != "") {
			expected = "a string matching the RegExp " + n.Pattern
		} else if val, ok := v.(string); ok && n.SingleLineTag && strings.Trim(val, jsWhitespace) != "" {
			return fmt.Errorf("A thread tag must be a single line of text.\n  at %s", path)
		} else if val, ok := v.(string); ok && n.MinLengthExpected != "" && (jsLength(val) < n.MinLength || n.Trim && jsLength(strings.Trim(val, jsWhitespace)) < n.MinLength) {
			expected = n.MinLengthExpected
		} else if _, ok := v.(string); ok && n.MinLength == 1 {
			expected = "a non-blank string"
		}
	case "Union":
		if id == storageContracts.Roots["ProviderConsumeResetCreditInput"] {
			var failures []error
			for _, member := range n.Members {
				failures = append(failures, f.failure(member, v, path))
			}
			return errors.Join(failures...)
		}
		if obj, ok := v.(object); ok {
			if err := graphTypenameError(n, obj, path); err != nil {
				return err
			}
		}
		var variants []string
		defaultMember := -1
		for _, member := range n.Members {
			key := "type"
			tag, ok := storageContracts.Nodes[member].Fields[key]
			if !ok {
				key = "_tag"
				tag, ok = storageContracts.Nodes[member].Fields[key]
			}
			if !ok {
				key = "kind"
				tag, ok = storageContracts.Nodes[member].Fields[key]
			}
			if !ok {
				key = "operation"
				tag, ok = storageContracts.Nodes[member].Fields[key]
			}
			if !ok || storageContracts.Nodes[tag].Type != "Literal" {
				break
			}
			if !slices.Contains(storageContracts.Nodes[member].Required, key) {
				defaultMember = member
			}
			value := storageContracts.Nodes[tag].Value
			if obj, ok := v.(object); ok && reflect.DeepEqual(obj[key], value) {
				if defaultMember >= 0 && defaultMember != member {
					return fmt.Errorf("%v\n%v", f.failure(defaultMember, v, path), f.failure(member, v, path))
				}
				return f.failure(member, v, path)
			}
			variants = append(variants, `{ readonly `+jsonValue(key)+`: `+jsonValue(value)+`, ... }`)
		}
		if len(variants) == len(n.Members) && defaultMember >= 0 {
			return f.failure(defaultMember, v, path)
		}
		if len(variants) > 0 && len(variants) == len(n.Members) {
			if path == "" {
				return fmt.Errorf("Expected %s", strings.Join(variants, " | "))
			}
			return fmt.Errorf("Expected %s\n  at %s", strings.Join(variants, " | "), path)
		}
		for _, child := range n.Members {
			t := storageContracts.Nodes[child].Type
			switch v.(type) {
			case object:
				if t == "Objects" || t == "Union" {
					return f.failure(child, v, path)
				}
			case []any:
				if t == "Arrays" {
					return f.failure(child, v, path)
				}
			case float64:
				if t == "Number" {
					return f.failure(child, v, path)
				}
			case string:
				if t == "Union" && stringLiteralUnion(child) {
					return f.failure(child, v, path)
				}
				if t == "String" || t == "DateTime" {
					return f.failure(child, v, path)
				}
			}
		}
	}
	if path == "" {
		return fmt.Errorf("Expected %s", expected)
	}
	return fmt.Errorf("Expected %s\n  at %s", expected, path)
}

// A GraphQL union tries the named variant and its catch-all variant.
func graphTypenameError(n storageShape, obj object, path string) error {
	var failures []string
	for _, member := range n.Members {
		id, ok := storageContracts.Nodes[member].Fields["__typename"]
		if !ok {
			return nil
		}
		tag := storageContracts.Nodes[id]
		if tag.Type == "Literal" && tag.Value != obj["__typename"] {
			continue
		}
		failures = append(failures, settingShapeError(member, obj, path).Error())
	}
	if len(failures) == 0 {
		return nil
	}
	return errors.New(strings.Join(failures, "\n"))
}

func decodeLegacyWritingStyle(value any) any {
	text, legacy := value.(string)
	if !legacy {
		return value
	}
	text = strings.Trim(text, jsWhitespace)
	if text == "" {
		return object{}
	}
	return object{"mode": "custom", "customInstructions": text}
}

func projectSettingValue(key string, v any, path string) (any, error) {
	id := projectSettingFields()[key]
	if key == "sourceControlWritingStyle" {
		id = storageContracts.Roots["SourceControlWritingStyleSettings"]
	}
	if key == "providerInstances" {
		if m, ok := v.(object); ok {
			trimmed := object{}
			for k, val := range m {
				name := strings.Trim(k, jsWhitespace)
				if name == "" {
					return nil, fmt.Errorf("Expected a non-blank string\n  at %s", settingPath(path, k))
				}
				trimmed[name] = val
			}
			v = trimmed
		}
	}
	out, ok := decodeStoredShape(id, v, key)
	if !ok {
		return nil, settingShapeError(id, v, path)
	}
	return out, nil
}

func setSparseMap(m object, key string, values object) {
	if len(values) == 0 {
		delete(m, key)
	} else {
		m[key] = values
	}
}

func storeProjectEntries(raw, entries object) {
	setSparseMap(raw, projectOverrides, entries)
	for mirror, key := range projectMirrors {
		values := object{}
		for id, entry := range entries {
			if v, ok := asObject(entry)[key]; ok {
				values[id] = v
			}
		}
		setSparseMap(raw, mirror, values)
	}
}

func applyProjectPatch(raw, patch object) error {
	entries := asObject(raw[projectOverrides])
	if entries == nil {
		entries = object{}
	}
	canonical := map[string]bool{}
	for _, key := range []string{projectOverrides, "projectAgentBrowserAccessOverrides", "projectAutoPullOverrides", "projectScriptOverrides"} {
		val, present := patch[key]
		if !present {
			continue
		}
		p := settingPath("[\"patch\"]", key)
		m, ok := val.(object)
		if !ok {
			return fmt.Errorf("Expected object\n  at %s", p)
		}
		for _, k := range slices.Sorted(maps.Keys(m)) {
			v := m[k]
			path := settingPath(p, k)
			id := strings.Trim(k, jsWhitespace)
			if id == "" {
				return fmt.Errorf("Expected a non-blank string\n  at %s", path)
			}
			current := asObject(entries[id])
			if key == projectOverrides {
				canonical[id] = true
				if v == nil {
					delete(entries, id)
					continue
				}
				fields, ok := v.(object)
				if !ok {
					return fmt.Errorf("Expected object | null\n  at %s", path)
				}
				next := object{}
				for name, existing := range current {
					if _, known := projectSettingFields()[name]; !known || name == "providerInstances" {
						next[name] = existing
					}
				}
				for _, name := range slices.Sorted(maps.Keys(fields)) {
					if _, ok := projectSettingFields()[name]; !ok {
						continue
					}
					out, err := projectSettingValue(name, fields[name], settingPath(path, name))
					if err != nil {
						if name == "worktreeSubmodules" {
							continue
						}
						return err
					}
					next[name] = out
				}
				setSparseMap(entries, id, next)
				continue
			}
			name := projectMirrors[key]
			var out any
			if v != nil {
				var err error
				out, err = projectSettingValue(name, v, path)
				if err != nil {
					if name != "defaultProjectScripts" {
						return fmt.Errorf("Expected boolean | null\n  at %s", path)
					}
					return err
				}
			}
			if canonical[id] {
				continue
			}
			if current == nil {
				current = object{}
			}
			if v == nil {
				delete(current, name)
			} else {
				current[name] = out
			}
			setSparseMap(entries, id, current)
		}
	}
	storeProjectEntries(raw, entries)
	return nil
}

func deletedProjectEntry(entry object) object {
	cleanup, ok := entry["worktreeCleanup"]
	if !ok {
		return nil
	}
	next := object{"worktreeCleanup": cleanup, "providerInstances": object{}}
	for key, value := range entry {
		if _, known := projectSettingFields()[key]; !known {
			next[key] = value
		}
	}
	return next
}

// Reconcile legacy columns once. An explicit reset must survive later restarts.
func (s *Server) reconcileProjectSettings(raw object, sweep bool) (bool, error) {
	fold := raw["projectSettingsFolded"] != true
	if !fold && !sweep {
		return false, nil
	}
	entries := asObject(raw[projectOverrides])
	if entries == nil {
		entries = object{}
	}
	if !fold && len(entries) == 0 {
		return false, nil
	}
	rows, e := s.db.Query("SELECT project_id,default_model_selection_json,coalesce(default_thread_env_mode,''),auto_pull,scripts_json,deleted_at IS NULL FROM projection_projects")
	if e != nil {
		return false, e
	}
	defer rows.Close()
	active := map[string]bool{}
	hasInputs := false
	for mirror := range projectMirrors {
		hasInputs = hasInputs || len(asObject(raw[mirror])) > 0
	}
	add := func(id, key string, value any) {
		entry := asObject(entries[id])
		if entry == nil {
			entry = object{}
			entries[id] = entry
		}
		if _, ok := entry[key]; !ok {
			entry[key] = value
		}
	}
	if fold {
		for mirror, key := range projectMirrors {
			for id, v := range asObject(raw[mirror]) {
				if v != nil {
					add(id, key, v)
				}
			}
		}
	}
	for rows.Next() {
		var id, mode, scripts string
		var model *string
		var auto, live bool
		if e = rows.Scan(&id, &model, &mode, &auto, &scripts, &live); e != nil {
			return false, e
		}
		active[id] = live
		if !live || !fold {
			continue
		}
		hasInputs = true
		if model != nil {
			var m object
			if json.Unmarshal([]byte(*model), &m) == nil && m != nil {
				if v, ok := decodeStoredShape(storageContracts.Roots["ModelSelection"], m, ""); ok {
					add(id, "defaultModelSelection", v)
				}
			}
		}
		if mode == "local" || mode == "worktree" {
			add(id, "defaultThreadEnvMode", mode)
		}
		if auto {
			add(id, "defaultAutoPull", true)
		}
		reset, present := asObject(raw["projectScriptOverrides"])[id]
		if !present || reset != nil {
			var a []any
			if json.Unmarshal([]byte(scripts), &a) == nil && len(a) > 0 {
				if v, err := projectSettingValue("defaultProjectScripts", a, ""); err == nil {
					add(id, "defaultProjectScripts", v)
				}
			}
		}
	}
	if e = rows.Err(); e != nil {
		return false, e
	}
	changed := fold && hasInputs
	if changed {
		raw["projectSettingsFolded"] = true
	}
	if sweep {
		for id, v := range entries {
			live, known := active[id]
			if live {
				continue
			}
			if !known {
				delete(entries, id)
			} else {
				next := deletedProjectEntry(asObject(v))
				if reflect.DeepEqual(next, v) {
					continue
				}
				setSparseMap(entries, id, next)
			}
			changed = true
		}
	}
	if changed {
		storeProjectEntries(raw, entries)
	}
	return changed, nil
}

func decodeProjectMutation(m object) (object, error) {
	union := storageContracts.Nodes[storageContracts.Roots["ProjectMutation"]]
	for _, id := range union.Members {
		shape := storageContracts.Nodes[id]
		if m["type"] != storageContracts.Nodes[shape.Fields["type"]].Value {
			continue
		}
		v, ok := decodeStoredShape(id, m, "")
		if !ok {
			return nil, settingShapeError(id, m, "")
		}
		return v.(object), nil
	}
	return nil, fmt.Errorf("Expected \"project.create\" | \"project.update\" | \"project.delete\"\n  at [\"type\"]")
}

func containsSettingReference(v any) bool {
	switch value := v.(type) {
	case object:
		if _, exists := value["reference"]; exists {
			if _, ok := decodeStoredShape(storageContracts.Roots["SecretReference"], value, ""); ok {
				return true
			}
		}
		for _, child := range value {
			if containsSettingReference(child) {
				return true
			}
		}
	case []any:
		for _, child := range value {
			if containsSettingReference(child) {
				return true
			}
		}
	}
	return false
}

func settingsWriteScopes(p object, instanceMutation bool) []string {
	var settings, providers, access, scripts bool
	for key, value := range p {
		switch key {
		case "mcpServers", "providers", "providerInstances", "usageLimitSources", "textGenerators", "secretProviders":
			providers = true
			if key == "secretProviders" {
				for _, entry := range asObject(value) {
					settings = settings || entry == nil
				}
			}
		case "requireConnectDeviceApproval", "enablePreviewTunnel":
			access = true
		default:
			settings = true
		}
		switch key {
		case "defaultProjectScripts":
			scripts = true
		case "projectScriptOverrides":
			for _, script := range asObject(value) {
				scripts = scripts || script != nil
			}
		case projectOverrides:
			for _, entry := range asObject(value) {
				for _, server := range asObject(asObject(entry)["mcpServers"]) {
					providers = providers || asObject(server)["transport"] != nil
				}
				_, ok := asObject(entry)["defaultProjectScripts"]
				scripts = scripts || ok
			}
		}
	}
	providers = providers || instanceMutation || containsSettingReference(p)
	var scopes []string
	if settings || (!providers && !access) {
		scopes = append(scopes, "settings:write")
	}
	if providers {
		scopes = append(scopes, "providers:manage")
	}
	if access {
		scopes = append(scopes, "access:write")
	}
	if scripts {
		scopes = append(scopes, "orchestration:operate")
	}
	return scopes
}

// Disk entries keep keys written by newer clients. Requests only apply recognized keys.
func decodeStoredProjectSettings(raw object) error {
	for _, key := range []string{"defaultAutoPull", "defaultProjectScripts", "projectSettingsFolded", "sidebarAutoSettleAfterDays", "sidebarAutoSettleOnMerge", "sidebarAutoSettleKeepPullRequests"} {
		v, present := raw[key]
		if !present {
			continue
		}
		if key == "projectSettingsFolded" {
			if _, ok := v.(bool); !ok {
				return fmt.Errorf("Expected boolean\n  at %s", settingPath("", key))
			}
			continue
		}
		out, err := projectSettingValue(key, v, settingPath("", key))
		if err != nil {
			return err
		}
		raw[key] = out
	}
	for _, key := range []string{"projectAgentBrowserAccessOverrides", "projectScriptOverrides", "projectAutoPullOverrides", projectOverrides} {
		value, present := raw[key]
		if !present {
			continue
		}
		table, ok := value.(object)
		path := settingPath("", key)
		if !ok {
			return fmt.Errorf("Expected object\n  at %s", path)
		}
		normalized := object{}
		for _, storedID := range slices.Sorted(maps.Keys(table)) {
			id := strings.Trim(storedID, jsWhitespace)
			p := settingPath(path, storedID)
			if id == "" {
				return fmt.Errorf("Expected a non-blank string\n  at %s", p)
			}
			value := table[storedID]
			if key != projectOverrides {
				if key == "projectScriptOverrides" && value == nil {
					normalized[id] = nil
					continue
				}
				out, err := projectSettingValue(projectMirrors[key], value, p)
				if err != nil {
					return err
				}
				normalized[id] = out
				continue
			}
			entry, ok := value.(object)
			if !ok {
				return fmt.Errorf("Expected object\n  at %s", p)
			}
			for _, name := range slices.Sorted(maps.Keys(entry)) {
				if _, ok := projectSettingFields()[name]; !ok {
					continue
				}
				v := entry[name]
				if name == "sourceControlWritingStyle" {
					v = decodeLegacyWritingStyle(v)
				}
				if name == "responseStreamingMode" {
					if v == "token" {
						v = "paragraph"
					}
				}
				out, err := projectSettingValue(name, v, settingPath(p, name))
				if err != nil {
					if name == "worktreeSubmodules" {
						delete(entry, name)
						continue
					}
					return err
				}
				entry[name] = out
			}
			normalized[id] = entry
		}
		raw[key] = normalized
	}
	return nil
}
