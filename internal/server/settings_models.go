package server

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
)

func normalizeStoredModelSettings(raw object) {
	for _, key := range []string{"defaultModelSelection", "fallbackModelSelection", "speechPostProcessingModelSelection", "textGenerationModelSelection", "favorites", "providerModelPreferences"} {
		value, present := raw[key]
		if !present {
			continue
		}
		id := serverSettingField(key)
		if key == "textGenerationModelSelection" {
			id = storageContracts.Roots["ModelSelection"]
		}
		if normalized, ok := decodeStoredShape(id, value, key); ok {
			raw[key] = normalized
		}
	}
}

func applyModelSettings(raw, patch, defaults object) error {
	if value, ok := patch["textGenerationModelSelection"]; ok {
		if err := patchTextGenerationModel(raw, defaults, value); err != nil {
			return err
		}
	}
	var migration object
	if value, ok := patch["migrateModelPreferences"]; ok {
		migration = asObject(value)
		if migration == nil {
			return fmt.Errorf("Expected object\n  at [\"patch\"][\"migrateModelPreferences\"]")
		}
	}
	for _, key := range []string{"favorites", "providerModelPreferences"} {
		var migrated any
		if value, ok := migration[key]; ok {
			var err error
			migrated, err = decodeModelPreference(key, value, settingPath(`["patch"]["migrateModelPreferences"]`, key))
			if err != nil {
				return err
			}
		}
		if raw[key] == nil && migrated != nil {
			raw[key] = migrated
		}
		if value, ok := patch[key]; ok {
			out, err := decodeModelPreference(key, value, settingPath(`["patch"]`, key))
			if err != nil {
				return err
			}
			raw[key] = out
		}
	}
	if err := applyModelToggles(raw, patch, "setModelFavorites", "favorite"); err != nil {
		return err
	}
	if err := applyModelToggles(raw, patch, "setModelsHidden", "hidden"); err != nil {
		return err
	}
	return applyProviderModelOrder(raw, patch)
}

func patchTextGenerationModel(raw, defaults object, value any) error {
	const key = "textGenerationModelSelection"
	path := settingPath(`["patch"]`, key)
	patch := asObject(value)
	if patch == nil {
		return fmt.Errorf("Expected object\n  at %s", path)
	}
	current := asObject(raw[key])
	if current == nil {
		current = asObject(defaults[key])
	}
	selection := maps.Clone(current)
	_, providerChanged := patch["instanceId"]
	_, modelChanged := patch["model"]
	if providerChanged || modelChanged {
		delete(selection, "options")
	}
	for _, field := range []string{"instanceId", "model", "options"} {
		if v, ok := patch[field]; ok {
			selection[field] = v
		}
	}
	value, err := serverSettingValue(key, selection, path)
	if err != nil {
		return err
	}
	selection = asObject(value)
	if _, optionsPatched := patch["options"]; optionsPatched && !providerChanged && !modelChanged && len(arrayField(selection, "options")) != 0 {
		selection["options"] = mergeTextGenerationOptions(arrayField(current, "options"), arrayField(selection, "options"))
	}
	if len(arrayField(selection, "options")) == 0 {
		delete(selection, "options")
	}
	if reflect.DeepEqual(selection, defaults[key]) {
		delete(raw, key)
	} else {
		raw[key] = selection
	}
	return nil
}

func mergeTextGenerationOptions(current, patch []any) []any {
	merged := make([]any, 0, len(current)+len(patch))
	positions := map[string]int{}
	for _, list := range [][]any{current, patch} {
		for _, option := range list {
			id := rawString(asObject(option), "id")
			if i, ok := positions[id]; ok {
				merged[i] = option
			} else {
				positions[id] = len(merged)
				merged = append(merged, option)
			}
		}
	}
	return merged
}

func decodeModelPreference(key string, value any, path string) (any, error) {
	// The settings snapshot is nullable, whereas the patch takes a list or map.
	shape := storageContracts.Nodes[serverSettingField(key)].Members[0]
	out, ok := decodeStoredShape(shape, value, key)
	if !ok {
		return nil, settingShapeError(shape, value, path)
	}
	if entries := asObject(out); entries != nil {
		normalized := object{}
		for _, k := range slices.Sorted(maps.Keys(entries)) {
			id, err := decodeModelProvider(k, settingPath(path, k))
			if err != nil {
				return nil, err
			}
			normalized[id] = entries[k]
		}
		out = normalized
	}
	return out, nil
}

func decodeModelProvider(value any, path string) (string, error) {
	id := storageContracts.Nodes[storageContracts.Roots["ModelSelection"]].Fields["instanceId"]
	out, ok := decodeStoredShape(id, value, "")
	if !ok {
		return "", settingShapeError(id, value, path)
	}
	return out.(string), nil
}

func applyModelToggles(raw, patch object, key, flag string) error {
	value, present := patch[key]
	if !present {
		return nil
	}
	changes, ok := value.([]any)
	if !ok {
		return fmt.Errorf("Expected array\n  at %s", settingPath(`["patch"]`, key))
	}
	if flag == "favorite" && raw["favorites"] == nil {
		raw["favorites"] = []any{}
	}
	favoriteArray := storageContracts.Nodes[serverSettingField("favorites")].Members[0]
	favorite := storageContracts.Nodes[favoriteArray].Item
	for i, value := range changes {
		path := fmt.Sprintf("%s[%d]", settingPath(`["patch"]`, key), i)
		pair, ok := decodeStoredShape(favorite, value, "")
		if !ok {
			return settingShapeError(favorite, value, path)
		}
		on, ok := asObject(value)[flag].(bool)
		if !ok {
			return fmt.Errorf("Expected boolean\n  at %s", settingPath(path, flag))
		}
		model := asObject(pair)
		if flag == "favorite" {
			toggleFavorite(raw, model, on)
		} else {
			prefs := providerModelPreferences(raw, rawString(model, "provider"))
			hidden := slices.DeleteFunc(slices.Clone(arrayField(prefs, "hiddenModels")), func(v any) bool {
				return v == model["model"]
			})
			if on {
				hidden = append(hidden, model["model"])
			}
			if hidden == nil {
				hidden = []any{}
			}
			prefs["hiddenModels"] = hidden
		}
	}
	return nil
}

func toggleFavorite(raw, model object, on bool) {
	favorites := arrayField(raw, "favorites")
	matches := func(v any) bool {
		saved := asObject(v)
		return rawString(saved, "provider") == model["provider"] && rawString(saved, "model") == model["model"]
	}
	if on {
		if !slices.ContainsFunc(favorites, matches) {
			raw["favorites"] = append(favorites, model)
		}
	} else {
		raw["favorites"] = slices.DeleteFunc(favorites, matches)
	}
}

func applyProviderModelOrder(raw, patch object) error {
	const key = "setProviderModelOrder"
	value, present := patch[key]
	if !present {
		return nil
	}
	path := settingPath(`["patch"]`, key)
	fields := asObject(value)
	if fields == nil {
		return fmt.Errorf("Expected object\n  at %s", path)
	}
	provider, err := decodeModelProvider(fields["provider"], settingPath(path, "provider"))
	if err != nil {
		return err
	}
	order, ok := fields["modelOrder"].([]any)
	if !ok {
		return fmt.Errorf("Expected array\n  at %s", settingPath(path, "modelOrder"))
	}
	normalized := make([]any, 0, len(order))
	for i, value := range order {
		model, ok := value.(string)
		if !ok {
			return fmt.Errorf("Expected string\n  at %s[%d]", settingPath(path, "modelOrder"), i)
		}
		normalized = append(normalized, strings.Trim(model, jsWhitespace))
	}
	providerModelPreferences(raw, provider)["modelOrder"] = normalized
	return nil
}

func providerModelPreferences(raw object, provider string) object {
	key := "providerModelPreferences"
	all := asObject(raw[key])
	if all == nil {
		all = object{}
		raw[key] = all
	}
	prefs := asObject(all[provider])
	if prefs == nil {
		prefs = object{"hiddenModels": []any{}, "modelOrder": []any{}}
		all[provider] = prefs
	}
	return prefs
}
