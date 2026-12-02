package server

// The official wire and disk formats store environment references beside an empty value.
func normalizedVariable(v object) object {
	out := object{"name": rawString(v, "name"), "value": rawString(v, "value"), "sensitive": v["sensitive"] == true}
	if ref := v["secret"]; secretReference(ref) {
		out["value"], out["sensitive"], out["secret"] = "", true, ref
	} else if v["valueRedacted"] == true && out["sensitive"] == true {
		out["valueRedacted"] = true
	}
	return out
}

type instanceSecretChanges struct {
	variables map[string][2]string
	inline    map[string]string
	before    map[string]any
	kept      map[string]bool
	changes   map[string]settingsSlotChange
}

func (c *instanceSecretChanges) field(slot string, value any) any {
	if value == secretMarker && secretReference(c.before[slot]) {
		return c.before[slot]
	}
	if text, ok := value.(string); ok {
		if c.literal(slot, text, text == secretMarker) {
			return secretMarker
		}
	}
	return value
}

func (c *instanceSecretChanges) literal(slot, text string, redacted bool) bool {
	if redacted {
		c.kept[slot] = true
		if c.changes[slot].value == nil {
			delete(c.changes, slot)
			if old := c.inline[slot]; old != "" {
				c.changes[slot] = settingsSlotChange{value: []byte(old), op: "write-secret"}
			}
		}
		return true
	}
	if text != "" {
		c.kept[slot] = true
		c.changes[slot] = settingsSlotChange{value: []byte(text), op: "write-secret"}
		return true
	}
	if !c.kept[slot] {
		c.changes[slot] = settingsSlotChange{value: nil, op: "remove-secret"}
	}
	return false
}

func (c *instanceSecretChanges) instance(id string, source object, collect bool) object {
	entry := providerEnvelope(source)
	visit := c.field
	if collect {
		visit = func(slot string, value any) any {
			c.before[slot] = value
			if text, ok := value.(string); ok && text != "" && text != secretMarker {
				c.inline[slot] = text
			}
			return value
		}
	}
	entry = mapProviderFields(id, entry, visit)
	if vars, ok := source["environment"].([]any); ok {
		env := make([]any, 0, len(vars))
		for _, item := range vars {
			env = append(env, c.variable(id, asObject(item), collect))
		}
		entry["environment"] = env
	}
	return entry
}

func (c *instanceSecretChanges) variable(id string, value object, collect bool) object {
	row := normalizedVariable(value)
	name := rawString(row, "name")
	slot := "provider-env-" + slotPart(id) + "-" + slotPart(name)
	c.variables[slot] = [2]string{id, name}
	if row["secret"] != nil {
		return row
	}
	if row["sensitive"] != true {
		if !collect && !c.kept[slot] {
			c.changes[slot] = settingsSlotChange{op: "remove-secret"}
		}
		return row
	}
	text := rawString(row, "value")
	if collect {
		c.before[slot] = text
		if row["valueRedacted"] != true && text != "" {
			c.inline[slot] = text
		}
	} else if c.literal(slot, text, row["valueRedacted"] == true) {
		row["value"], row["valueRedacted"] = "", true
	}
	return row
}

func prepareInstanceSecrets(raw, before object, changes map[string]settingsSlotChange) {
	c := instanceSecretChanges{variables: map[string][2]string{}, inline: map[string]string{}, before: map[string]any{}, kept: map[string]bool{}, changes: changes}
	for id, v := range before {
		c.instance(id, asObject(v), true)
	}
	next := object{}
	for id, v := range asObject(raw["providerInstances"]) {
		next[id] = c.instance(id, asObject(v), false)
	}
	for slot, old := range c.before {
		if _, literal := old.(string); literal && !c.kept[slot] {
			if _, planned := changes[slot]; !planned {
				changes[slot] = settingsSlotChange{value: nil, op: "remove-stale-secret"}
			}
		} else if c.kept[slot] && changes[slot].value == nil {
			delete(changes, slot)
		}
	}
	for slot, names := range c.variables {
		if change, ok := changes[slot]; ok {
			change.instance, change.variable = names[0], names[1]
			changes[slot] = change
		}
	}
	if len(next) > 0 {
		raw["providerInstances"] = next
	} else {
		delete(raw, "providerInstances")
	}
}

func (c settingsSlotChange) failure(err error) error {
	if c.instance != "" {
		return providerEnvError(err, c.instance, c.variable)
	}
	return err
}
