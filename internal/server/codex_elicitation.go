package server

import (
	"cmp"
	"regexp"
	"strings"
)

var allowOnce = regexp.MustCompile(`(?i)^(once|accept|approve|allow)([_\s-]*(once([_\s-]*only)?|this[_\s-]*time))?$`)
var appPrompt = regexp.MustCompile(`(?i)^Allow ChatGPT to use (.+?)\?$`)

func persistenceDecision(value string) string {
	value = strings.ToLower(value)
	if strings.Contains(value, "session") {
		return "acceptForSession"
	}
	for _, word := range []string{"always", "permanent", "forever", "persistent"} {
		if strings.Contains(value, word) {
			return "acceptAlways"
		}
	}
	return ""
}

func elicitationApp(params object) string {
	meta := asObject(params["_meta"])
	target, tool := asObject(meta["target"]), asObject(meta["tool_params"])
	var app string
	if match := appPrompt.FindStringSubmatch(rawString(params, "message")); match != nil {
		app = match[1]
	}
	return cmp.Or(rawString(meta, "app_name"), rawString(meta, "appName"), rawString(meta, "app"),
		rawString(target, "app"), rawString(target, "name"), rawString(tool, "app_name"), rawString(tool, "app"),
		app, rawString(meta, "connector_name"), rawString(meta, "connectorName"), rawString(params, "serverName"))
}

// Each decision needs a complete form response. Full access uses only the one-time response.
func elicitationChoices(params object) ([]object, map[string]object) {
	switch params["mode"] {
	case "form", "openai/form", "openaiForm":
	default:
		return nil, nil
	}
	meta, schema := asObject(params["_meta"]), asObject(params["requestedSchema"])
	labels := map[string]string{"accept": "Approve"}
	persist := arrayField(meta, "persist")
	if value, ok := meta["persist"].(string); ok {
		persist = []any{value}
	}
	for _, v := range persist {
		value, _ := v.(string)
		labels[persistenceDecision(value)] = ""
	}
	if meta["allowPersistentApproval"] == true {
		labels["acceptAlways"] = ""
	}
	contents := map[string]object{"accept": {}, "acceptForSession": {}, "acceptAlways": {}}
	for name, raw := range asObject(schema["properties"]) {
		field := asObject(raw)
		choose := func(value, label string) {
			key := persistenceDecision(value)
			if key != "" {
				labels[key] = label
			} else if allowOnce.MatchString(strings.TrimSpace(value)) {
				key = "accept"
			} else {
				return
			}
			if _, exists := contents[key][name]; !exists {
				contents[key][name] = value
			}
		}
		if oneOf := arrayField(field, "oneOf"); oneOf != nil {
			for _, option := range oneOf {
				choose(rawString(asObject(option), "const"), rawString(asObject(option), "title"))
			}
		} else {
			names := arrayField(field, "enumNames")
			for i, option := range arrayField(field, "enum") {
				value, _ := option.(string)
				var label string
				if i < len(names) {
					label, _ = names[i].(string)
				}
				choose(value, label)
			}
		}
		toggle := field["type"] == "boolean" && (strings.EqualFold(name, "persist") ||
			persistenceDecision(name) != "" || persistenceDecision(rawString(field, "title")) != "" ||
			persistenceDecision(rawString(field, "description")) != "")
		if toggle {
			labels["acceptAlways"] = rawString(field, "title")
		}
		for key, content := range contents {
			if _, exists := content[name]; exists {
				continue
			}
			if toggle {
				content[name] = key == "acceptAlways"
			} else if field["default"] != nil {
				content[name] = field["default"]
			}
		}
	}
	options := []object{{"decision": "cancel", "label": "Cancel"}, {"decision": "decline", "label": "Decline"}}
	replies := map[string]object{"cancel": {"action": "cancel"}, "decline": {"action": "decline"}}
choices:
	for _, key := range []string{"acceptForSession", "acceptAlways", "accept"} {
		label, offered := labels[key]
		if !offered {
			continue
		}
		content := contents[key]
		for _, required := range arrayField(schema, "required") {
			if name, ok := required.(string); ok && content[name] == nil {
				continue choices
			}
		}
		reply := object{"action": "accept"}
		if schema != nil {
			reply["content"] = content
		}
		switch key {
		case "acceptForSession":
			label = cmp.Or(label, "Always allow this session")
			reply["_meta"] = object{"persist": "session"}
		case "acceptAlways":
			label = cmp.Or(label, "Always allow")
			reply["_meta"] = object{"persist": "always"}
		}
		replies[key] = reply
		options = append(options, object{"decision": key, "label": label})
	}
	return options, replies
}
