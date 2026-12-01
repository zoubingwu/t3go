package server

import (
	"net/url"
	"slices"
	"strconv"
	"strings"
)

func schemaTypeApplies(value any, want string) bool {
	known := func(t any) bool {
		switch t {
		case "null", "string", "number", "integer", "boolean", "array", "object":
			return true
		}
		return false
	}
	if types, ok := value.([]any); ok {
		return slices.Contains(types, any(want)) || slices.ContainsFunc(types, func(t any) bool { return !known(t) })
	}
	return !known(value) || value == want
}

// The release compiles only the branches and local definitions used by the schema.
func usableOutputSchema(root object) bool {
	visited := map[string]bool{}
	var check func(any, bool, bool) bool
	check = func(value any, nested, isRoot bool) bool {
		m := asObject(value)
		if m == nil {
			return true
		}
		if n, ok := m["not"].(object); ok && len(n) == 0 {
			return true
		}
		for _, key := range []string{"$dynamicRef", "contains", "dependentRequired", "dependentSchemas", "not", "unevaluatedItems", "unevaluatedProperties"} {
			if _, ok := m[key]; ok {
				return false
			}
		}
		_, hasIf := m["if"]
		_, hasThen := m["then"]
		_, hasElse := m["else"]
		if hasIf && (hasThen || hasElse) {
			return false
		}
		if _, hasID := m["$id"].(string); hasID && !isRoot {
			nested = true
		}
		if _, ok := m["pattern"].(string); ok && schemaTypeApplies(m["type"], "string") {
			return false
		}
		structured := func(v any) bool {
			switch v.(type) {
			case object, []any:
				return true
			}
			return false
		}
		if structured(m["const"]) || slices.ContainsFunc(arrayField(m, "enum"), structured) {
			return false
		}
		child := func(v any) bool { return check(v, nested, false) }
		if schemaTypeApplies(m["type"], "object") {
			if len(asObject(m["patternProperties"])) > 0 || !child(m["propertyNames"]) || !child(m["additionalProperties"]) {
				return false
			}
			for _, v := range asObject(m["properties"]) {
				if !child(v) {
					return false
				}
			}
		}
		if schemaTypeApplies(m["type"], "array") {
			if !child(m["items"]) {
				return false
			}
			for _, v := range arrayField(m, "prefixItems") {
				if !child(v) {
					return false
				}
			}
		}
		for _, key := range []string{"allOf", "oneOf", "anyOf"} {
			for _, v := range arrayField(m, key) {
				if !child(v) {
					return false
				}
			}
		}
		ref, ok := m["$ref"].(string)
		if !ok {
			return true
		}
		if nested {
			return false
		}
		if visited[ref] {
			return true
		}
		visited[ref] = true
		path, err := url.PathUnescape(ref)
		if err != nil || !strings.HasPrefix(path, "#/$defs/") {
			return false
		}
		var target any = root["$defs"]
		nested = false
		for token := range strings.SplitSeq(strings.TrimPrefix(path, "#/$defs/"), "/") {
			token = strings.ReplaceAll(strings.ReplaceAll(token, "~1", "/"), "~0", "~")
			switch t := target.(type) {
			case object:
				if _, ok := t["$id"].(string); ok {
					nested = true
				}
				target = t[token]
			case []any:
				i, err := strconv.Atoi(token)
				if err != nil || i < 0 || i >= len(t) || strconv.Itoa(i) != token {
					return false
				}
				target = t[i]
			default:
				return false
			}
		}
		return target != nil && check(target, nested, false)
	}
	return check(root, false, true)
}

func outputPromptProblem(schema object, text string, attachments int) string {
	if schema == nil {
		return ""
	}
	if attachments == 0 && (queuedGoalCommand.MatchString(text) || strings.EqualFold(text, "/compact") || strings.EqualFold(text, "/logout")) {
		return "A command cannot be asked for a result. Ask for it in a message."
	}
	if legacyEncodedLength(schema) > 32000 {
		return "The output schema is larger than 32000 characters."
	}
	if !usableOutputSchema(schema) {
		return "The output schema is not a usable JSON Schema."
	}
	return ""
}

func outputPrompt(text string, schema any) string {
	if schema == nil {
		return text
	}
	return text + "\n\nA program reads the result of this turn, not a person.\nWhen the work is done, call the `t3_submit_output` tool once with `json` set to JSON text matching this JSON Schema:\n" + jsJSON(schema) + "\nIf you could not finish, still submit, with the fields that say so. A rejected submission names what did not fit: correct it and submit again."
}
