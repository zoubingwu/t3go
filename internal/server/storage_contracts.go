package server

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"math"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

//go:embed storage_contracts.json
var storageContractJSON []byte

type storageShape struct {
	Type, Pattern                                       string
	SingleLineTag, Trim, ASCIITrim, IgnoreCase, Integer bool
	MinLengthExpected                                   string
	MinLength, MaxLength, EncodedMaxLength              int
	Minimum, Maximum, ExclusiveMinimum                  *float64
	Bounds                                              []struct {
		Minimum, Maximum *float64
		Expected         string
	}
	Value                   any
	Members                 []int
	Item                    int
	Index                   *int
	Fields                  map[string]int
	Order, Required, IDKeys []string
	Defaults                object
	pattern                 *regexp.Regexp
	ExcludedTypenames       []string
	excluded                []string
}

var itemShapes = map[string]int{}
var storageContracts struct {
	GraphDocuments map[string]string
	Roots          map[string]int
	Nodes          []storageShape
}

func init() {
	if err := json.Unmarshal(storageContractJSON, &storageContracts); err != nil {
		panic(err)
	}
	for _, id := range storageContracts.Nodes[storageContracts.Roots["OrchestrationV2TurnItemJson"]].Members {
		n := &storageContracts.Nodes[id]
		kind := storageContracts.Nodes[n.Fields["type"]].Value.(string)
		itemShapes[kind] = id
	}
	for i := range storageContracts.Nodes {
		n := &storageContracts.Nodes[i]
		if n.Pattern == "" {
			continue
		}
		pattern := n.Pattern
		if rest, ok := strings.CutPrefix(pattern, "^(?!(?:"); ok {
			names, suffix, _ := strings.Cut(rest, ")$)")
			n.excluded = strings.Split(names, "|")
			if suffix == "" {
				continue
			}
			pattern = "^" + suffix
		}
		pattern = strings.ReplaceAll(pattern, `\/`, "/")
		pattern = strings.ReplaceAll(pattern, `\u200c\u200d`, "\u200c\u200d")
		const uploadPrefix = "^/api/attachments/upload/"
		if strings.HasPrefix(pattern, uploadPrefix+`(?!\.{1,2}$)`) {
			n.excluded = []string{"/api/attachments/upload/.", "/api/attachments/upload/.."}
			pattern = uploadPrefix + strings.TrimPrefix(pattern, uploadPrefix+`(?!\.{1,2}$)`)
		}
		if n.IgnoreCase {
			pattern = "(?i)" + pattern
		}
		n.pattern = regexp.MustCompile(pattern)
	}
}

func legacyDecode(name, raw string) any {
	return decodeStoredJSON(name, []byte(raw))
}

func decodeStoredJSON(name string, raw []byte) any {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return nil
	}
	shape, ok := storageContracts.Roots[name]
	if !ok {
		return nil
	}
	if m, ok := v.(object); ok {
		model := m
		if name != "ModelSelection" {
			model, _ = m["modelSelection"].(object)
		}
		if _, ok := model["options"].(object); ok {
			var fields map[string]json.RawMessage
			json.Unmarshal(raw, &fields)
			if name != "ModelSelection" {
				nested := fields["modelSelection"]
				fields = nil
				json.Unmarshal(nested, &fields)
			}
			model["options"] = legacyOptions(fields["options"])
		}
		if name == "OrchestrationV2TurnItemJson" {
			shape, ok = itemShapes[rawString(m, "type")]
			if !ok {
				return nil
			}
		}
	}
	out, ok := decodeStoredShape(shape, v, "")
	if !ok {
		return nil
	}
	return out
}

func legacyArray(name, raw string) []any {
	var values []any
	out := []any{}
	if json.Unmarshal([]byte(raw), &values) != nil {
		return out
	}
	for _, v := range values {
		d, ok := decodeStoredShape(storageContracts.Roots[name], v, "")
		if !ok {
			return []any{}
		}
		out = append(out, d)
	}
	return out
}

func legacyOptions(raw []byte) []any {
	// Object.entries enumerates integer keys first and other keys in insertion order.
	result := []any{}
	canonical, err := legacyJSONStringify(raw)
	if err != nil {
		return result
	}
	d := json.NewDecoder(strings.NewReader(canonical))
	d.Token()
	for d.More() {
		key, _ := d.Token()
		var value any
		if d.Decode(&value) != nil {
			break
		}
		id := strings.Trim(key.(string), jsWhitespace)
		if id == "" {
			continue
		}
		switch x := value.(type) {
		case bool:
		case string:
			value = strings.Trim(x, jsWhitespace)
			if value == "" {
				continue
			}
		default:
			continue
		}
		result = append(result, object{"id": id, "value": value})
	}
	return result
}

func legacyEncodedLength(v any) int {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if enc.Encode(v) != nil {
		return math.MaxInt
	}
	canonical, err := legacyJSONStringify(bytes.TrimSpace(b.Bytes()))
	if err != nil {
		return math.MaxInt
	}
	return jsLength(canonical)
}

func safeInteger(x float64) bool {
	return math.Trunc(x) == x && math.Abs(x) <= 1<<53-1
}

func decodeStoredShape(id int, v any, key string) (any, bool) {
	n := &storageContracts.Nodes[id]
	switch n.Type {
	case "String":
		s, ok := v.(string)
		if !ok {
			return nil, false
		}
		if n.EncodedMaxLength > 0 && jsLength(s) > n.EncodedMaxLength {
			return nil, false
		}
		if n.Trim {
			chars := jsWhitespace
			if n.ASCIITrim || key == "branch" {
				chars = " \t\r\n\v\f"
			}
			s = strings.Trim(s, chars)
		}
		if n.SingleLineTag && strings.ContainsFunc(s, unicode.IsControl) {
			return nil, false
		}
		if n.MinLength == 0 && n.MaxLength == 0 && n.pattern == nil && len(n.excluded) == 0 && len(n.ExcludedTypenames) == 0 {
			return s, true
		}
		size := jsLength(s)
		return s, size >= n.MinLength && (n.MaxLength == 0 || size <= n.MaxLength) && (n.pattern == nil || n.pattern.MatchString(s)) && !slices.Contains(n.excluded, s) && !slices.Contains(n.ExcludedTypenames, s)
	case "Number":
		x, ok := v.(float64)
		return x, ok && (!n.Integer || safeInteger(x)) && (n.ExclusiveMinimum == nil || x > *n.ExclusiveMinimum) && (n.Minimum == nil || x >= *n.Minimum) && (n.Maximum == nil || x <= *n.Maximum)
	case "Boolean":
		x, ok := v.(bool)
		return x, ok
	case "Literal":
		return v, v == n.Value
	case "Null":
		return nil, v == nil
	case "Unknown":
		return v, key != "payload" || legacyEncodedLength(v) <= 64000
	case "DurationMillis":
		switch v {
		case "Infinity", "-Infinity":
			return v, true
		case "NaN":
			return float64(0), true
		}
		x, ok := v.(float64)
		if !ok || math.Trunc(x) == x {
			return x, ok
		}
		return math.Floor(x*1e6+0.5) / 1e6, true
	case "DateTime":
		s, ok := v.(string)
		if !ok {
			return nil, false
		}
		s = legacyDate(s, "")
		return s, s != ""
	case "Suspend":
		return decodeStoredShape(n.Item, v, key)
	case "Union":
		for _, member := range n.Members {
			if out, ok := decodeStoredShape(member, v, key); ok {
				return out, true
			}
		}
	case "Arrays":
		a, ok := v.([]any)
		if !ok || len(a) < n.MinLength || (n.MaxLength > 0 && len(a) > n.MaxLength) {
			return nil, false
		}
		item := n.Item
		context := key == "records"
		if context {
			if len(a) > 200 || legacyEncodedLength(a) > 16000000 {
				return nil, false
			}
			item = storageContracts.Roots["ComposerContextRecord"]
		}
		seen := map[string]bool{}
		out := make([]any, 0, len(a))
		for _, x := range a {
			d, ok := decodeStoredShape(item, x, "")
			if !ok {
				if context {
					continue
				}
				return nil, false
			}
			if context {
				id := rawString(d.(object), "contextId")
				if seen[id] {
					return nil, false
				}
				seen[id] = true
			}
			out = append(out, d)
		}
		return out, true
	case "Objects":
		m, ok := v.(object)
		if !ok {
			return nil, false
		}
		if id == storageContracts.Roots["ModelSelection"] {
			if _, ok := m["instanceId"]; !ok {
				m["instanceId"] = m["provider"]
			}
			if m["options"] == nil {
				delete(m, "options")
			}
		}
		return decodeStoredFields(n, m)
	}
	return nil, false
}

func decodeStoredFields(n *storageShape, m object) (object, bool) {
	out := object{}
	if n.Index != nil {
		for k, v := range m {
			x, ok := decodeStoredShape(*n.Index, v, "")
			if !ok {
				return nil, false
			}
			out[k] = x
		}
	}
	for name, id := range n.Fields {
		v, present := m[name]
		if !present {
			if def, ok := n.Defaults[name]; ok {
				out[name] = def
				continue
			}
			if slices.Contains(n.Required, name) {
				return nil, false
			}
			continue
		}
		value, ok := decodeStoredShape(id, v, name)
		if !ok {
			switch name {
			case "tags":
				value = []any{}
			case "opens":
				value = nil
			default:
				return nil, false
			}
		}
		out[name] = value
	}
	if line, ok := out["lineEnd"].(float64); ok {
		if start, ok := out["lineStart"].(float64); ok && line < start {
			return nil, false
		}
	}
	if end, ok := out["endIndex"].(float64); ok {
		if start, ok := out["startIndex"].(float64); ok && end < start {
			return nil, false
		}
	}
	if _, ok := out["prefix"]; ok && out["messageId"] != nil {
		if out["end"].(float64) <= out["start"].(float64) || strings.Trim(rawString(out, "text"), jsWhitespace) == "" {
			return nil, false
		}
	}
	if out["format"] == "element-tree" && legacyEncodedLength(out) > 32000 {
		return nil, false
	}
	return out, true
}
