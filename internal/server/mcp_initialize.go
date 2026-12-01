package server

func mcpOptionalFields[T any](m object, names ...string) bool {
	for _, name := range names {
		if v, present := m[name]; present {
			if _, ok := v.(T); !ok {
				return false
			}
		}
	}
	return true
}

func mcpClientInfo(info object) bool {
	_, name := info["name"].(string)
	_, version := info["version"].(string)
	return name && version && mcpOptionalFields[string](info, "title")
}

func mcpInitializeParams(params object) bool {
	_, version := params["protocolVersion"].(string)
	caps := asObject(params["capabilities"])
	if !version || caps == nil || !mcpClientInfo(asObject(params["clientInfo"])) || !mcpOptionalFields[object](params, "_meta") {
		return false
	}
	if token, present := asObject(params["_meta"])["progressToken"]; present {
		switch token.(type) {
		case string, float64:
		default:
			return false
		}
	}
	if !mcpOptionalFields[object](caps, "experimental", "extensions", "roots", "sampling", "elicitation") {
		return false
	}
	for _, v := range asObject(caps["experimental"]) {
		if asObject(v) == nil {
			return false
		}
	}
	return mcpOptionalFields[bool](asObject(caps["roots"]), "listChanged")
}
