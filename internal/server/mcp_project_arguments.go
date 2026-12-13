package server

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

func decodeMcpProjectArguments(shape int, args object, body []byte) string {
	modelField := "defaultModelSelection"
	if args["modelSelection"] != nil {
		modelField = "modelSelection"
	}
	if model := asObject(args[modelField]); model != nil {
		if _, ok := model["model"]; ok {
			if model["instanceId"] == nil {
				model["instanceId"], _ = model["provider"].(string)
				if model["instanceId"] == "" {
					model["instanceId"] = nil
				}
			}
			if asObject(model["options"]) != nil {
				raw := rawObjectField(rawObjectField(body, "params"), "arguments")
				model["options"] = legacyOptions(rawObjectField(rawObjectField(raw, modelField), "options"))
			}
			if model["options"] == nil {
				delete(model, "options")
			}
		}
	}
	var issues []string
	decoded := mcpProjectObject(storageContracts.Nodes[shape], args, "", &issues)
	if key, ok := args["clientRequestId"].(string); ok && strings.ContainsRune(key, '\ufffd') && mcpUnpairedKey(rawObjectField(rawObjectField(rawObjectField(body, "params"), "arguments"), "clientRequestId")) {
		issues = append(issues, "clientRequestId must contain valid paired Unicode surrogates.\n  at [\"clientRequestId\"]")
	}
	if len(issues) == 0 {
		clear(args)
		maps.Copy(args, decoded)
	}
	return strings.Join(issues, "\n")
}

func mcpProjectObject(n storageShape, obj object, path string, issues *[]string) object {
	out := object{}
	if n.Index != nil {
		for _, key := range slices.Sorted(maps.Keys(obj)) {
			if _, declared := n.Fields[key]; !declared {
				out[key] = decodeMcpProjectField(*n.Index, obj[key], key, settingPath(path, key), issues)
			}
		}
	}
	for _, key := range n.Order {
		value, ok := obj[key]
		fieldPath := settingPath(path, key)
		if !ok {
			if slices.Contains(n.Required, key) {
				*issues = append(*issues, "Missing key\n  at "+fieldPath)
			}
			continue
		}
		field := n.Fields[key]
		if value == nil && !slices.Contains(n.Required, key) {
			members := mcpShapeVariants(field)
			nullable, optional := false, false
			for _, id := range members {
				switch storageContracts.Nodes[id].Type {
				case "Null":
					nullable = true
				case "Undefined":
					optional = true
				}
			}
			if optional && !nullable {
				continue
			}
		}
		if key == "upload" && field == storageContracts.Roots["AgentAttachmentCreateUploadUrlInput"] {
			out[key] = decodeMcpUpload(field, value, fieldPath, issues)
		} else if key == "schedule" && field == storageContracts.Nodes[storageContracts.Roots["mcp-input:schedule_task"]].Fields["schedule"] {
			out[key] = decodeMcpTaskSchedule(value, fieldPath, issues)
		} else {
			out[key] = decodeMcpProjectField(field, value, key, fieldPath, issues)
		}
	}
	return out
}

func mcpShapeVariants(id int) []int {
	n := storageContracts.Nodes[id]
	if n.Type != "Union" {
		return []int{id}
	}
	var variants []int
	for _, member := range n.Members {
		variants = append(variants, mcpShapeVariants(member)...)
	}
	return variants
}

func decodeMcpProjectField(id int, v any, key, path string, issues *[]string) any {
	variants := mcpShapeVariants(id)
	if key == "defaultModelSelection" && v != nil && asObject(v) == nil {
		*issues = append(*issues, "Expected object\n  at "+path)
		return nil
	}
	if obj := asObject(v); obj != nil && len(variants) > 1 {
		// Untagged object unions, including stored secrets and secret references, can share the same JSON type.
		for _, child := range variants {
			n := storageContracts.Nodes[child]
			if n.Type != "Objects" {
				continue
			}
			if _, ok := decodeStoredShape(child, v, key); ok {
				return mcpProjectObject(n, obj, path, issues)
			}
		}
	}
	var labels, matching []string
	format := shapeErrorFormat{undefinedLabel: "null"}
variantLoop:
	for _, child := range variants {
		n := storageContracts.Nodes[child]
		label := format.label(child)
		switch n.Type {
		case "Objects":
			obj := asObject(v)
			for _, discriminator := range []string{"kind", "type"} {
				tag, ok := n.Fields[discriminator]
				if !ok || storageContracts.Nodes[tag].Type != "Literal" {
					continue
				}
				value := storageContracts.Nodes[tag].Value
				label = `{ readonly "` + discriminator + `": ` + jsonValue(value) + `, ... }`
				if obj != nil && obj[discriminator] != value {
					matching = append(matching, label)
					labels = append(labels, label)
					continue variantLoop
				}
			}
			if obj != nil {
				if child == storageContracts.Roots["ModelSelection"] || key == "defaultModelSelection" {
					if _, present := obj["model"]; !present {
						*issues = append(*issues, "Missing key\n  at "+settingPath(path, "model"))
						return nil
					}
				}
				return mcpProjectObject(n, obj, path, issues)
			}
		case "Arrays":
			if a, ok := v.([]any); ok {
				out := make([]any, len(a))
				for i, item := range a {
					out[i] = decodeMcpProjectField(n.Item, item, "", fmt.Sprintf("%s[%d]", path, i), issues)
				}
				if len(a) < n.MinLength || n.MaxLength > 0 && len(a) > n.MaxLength {
					*issues = append(*issues, format.failure(child, v, path).Error())
				}
				return out
			}
		case "Literal":
			if v == n.Value {
				return v
			}
			if _, ok := v.(string); ok {
				matching = append(matching, label)
			}
		default:
			if decoded, ok := decodeStoredShape(child, v, key); ok {
				return decoded
			}
			_, isNumber := v.(float64)
			_, isString := v.(string)
			if isNumber && n.Type == "Number" || isString && n.Type == "String" {
				*issues = append(*issues, format.failure(child, v, path).Error())
				return nil
			}
		}
		labels = append(labels, label)
	}
	if len(matching) > 0 {
		labels = matching
	}
	*issues = append(*issues, "Expected "+strings.Join(labels, " | ")+"\n  at "+path)
	return nil
}
