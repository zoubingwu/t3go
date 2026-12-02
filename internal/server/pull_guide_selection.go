package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"time"
)

func guideModelUsable(provider object, slug string) bool {
	if provider["supportsTextGeneration"] == false {
		return false
	}
	for _, m := range providerRows(provider["models"]) {
		if m["slug"] == slug {
			return m["supportsTextGeneration"] != false
		}
	}
	return true
}

func guideQuotaExhausted(provider object, model string, now int64) bool {
	windows := providerRows(asObject(provider["usageLimits"])["windows"])
	driver := str(provider, "driver")
	plan := slices.ContainsFunc(windows, func(w object) bool { return w["id"] == "primary" || w["id"] == "secondary" })
	api, auto := false, false
	family, _, _ := strings.Cut(model, "/")
	for _, w := range windows {
		percent, _ := w["usedPercent"].(float64)
		if percent < 100 {
			continue
		}
		if ids := arrayField(w, "modelIds"); ids != nil && !slices.Contains(ids, any(model)) {
			continue
		}
		if ids := arrayField(w, "providerIds"); ids != nil && !slices.Contains(ids, any(family)) {
			continue
		}
		if reset, ok := legacyTime(str(w, "resetsAt")); ok && reset <= now {
			continue
		}
		switch driver {
		case "cursor":
			api = api || w["id"] == "apiPercentUsed"
			auto = auto || w["id"] == "autoPercentUsed"
		case "codex":
			if w["id"] != "individual" || !plan {
				return true
			}
		case "opencode":
			if !strings.HasPrefix(str(w, "id"), "go_") || family == "opencode-go" {
				return true
			}
		default:
			return true
		}
	}
	if driver != "cursor" || !api {
		return false
	}
	for _, prefix := range []string{"auto", "default", "grok", "composer"} {
		if strings.HasPrefix(model, prefix) {
			return auto
		}
	}
	return true
}

func guidePreferredModel(settings object, project string, providers map[string]object) object {
	for _, field := range []string{"reviewGuideModelSelection", "sourceControlWriterModelSelection"} {
		model := asObject(settings[field])
		id := str(model, "instanceId")
		if generator := asObject(asObject(settings["textGenerators"])[id]); generator != nil {
			if field == "sourceControlWriterModelSelection" && generator["enabled"] == true {
				return model
			}
			continue
		}
		row := providers[id]
		if projectProviderEnabled(settings, project, id) && row["enabled"] == true && row["availability"] != "unavailable" && row["supportsTextGeneration"] != false {
			return model
		}
	}
	return asObject(settings["textGenerationModelSelection"])
}

// The two built-in investigators precede additional instances in settings file order.
func (s *Server) guideCandidateIDs(settings object) []string {
	ids := []string{"codex", "claudeAgent"}
	instances := asObject(settings["providerInstances"])
	if len(instances) == 0 {
		return ids
	}
	raw, _ := os.ReadFile(s.settingsPath())
	dec := json.NewDecoder(bytes.NewReader(rawObjectField(lenientJSON(raw), "providerInstances")))
	if opening, err := dec.Token(); err == nil && opening == json.Delim('{') {
		for dec.More() {
			name, err := dec.Token()
			if err != nil {
				break
			}
			var skip json.RawMessage
			if dec.Decode(&skip) != nil {
				break
			}
			id := name.(string)
			if instances[id] != nil && !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(instances)) {
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

func (s *Server) guideModels(settings object, project string) (preferred, runner object, err error) {
	s.mu.Lock()
	providers := maps.Clone(s.providers.byID)
	s.mu.Unlock()
	preferred = guidePreferredModel(settings, project, providers)
	id, slug := str(preferred, "instanceId"), str(preferred, "model")
	row := providers[id]
	generator := asObject(asObject(settings["textGenerators"])[id]) != nil
	disabled := row["enabled"] == false
	now := time.Now().UnixMilli()
	probeFailed := row["status"] == "error" && (row["installed"] != true || asObject(row["auth"])["status"] == "unauthenticated")
	if !generator && !disabled && !(row["enabled"] == true && (!guideModelUsable(row, slug) || probeFailed)) && !guideQuotaExhausted(row, slug, now) {
		return preferred, preferred, nil
	}
	instances := asObject(settings["providerInstances"])
	threadDefault := asObject(settings["defaultModelSelection"])
	var sameInstance object
	for _, candidate := range s.guideCandidateIDs(settings) {
		driver := instanceDriver(instances, candidate)
		if driver != "codex" && driver != "claudeAgent" {
			continue
		}
		p := providers[candidate]
		if !projectProviderEnabled(settings, project, candidate) || p["enabled"] != true || p["installed"] != true || p["status"] == "error" || p["availability"] == "unavailable" || asObject(p["auth"])["status"] == "unauthenticated" {
			continue
		}
		defaultSlug := "gpt-6-luna"
		if driver == "claudeAgent" {
			defaultSlug = "claude-haiku-5-5"
		}
		choices := []object{{"instanceId": candidate, "model": defaultSlug}}
		if threadDefault["instanceId"] == candidate {
			for _, v := range arrayField(asObject(asObject(instances[candidate])["config"]), "customModels") {
				if name := str(threadDefault, "model"); v == name || str(asObject(v), "slug") == name {
					choices = append([]object{threadDefault}, choices...)
					break
				}
			}
		}
		for _, m := range choices {
			name := str(m, "model")
			if !guideModelUsable(p, name) || guideQuotaExhausted(p, name, now) {
				continue
			}
			if candidate != id {
				return preferred, m, nil
			}
			if name != slug && sameInstance == nil {
				sameInstance = m
			}
		}
	}
	if !generator && sameInstance != nil {
		return preferred, sameInstance, nil
	}
	if generator {
		return nil, nil, errors.New("Review guides need a coding agent that can read the checkout. None is ready. Pick Codex or Claude as the review guide model in Settings → Source control & issues.")
	}
	if disabled {
		return nil, nil, errors.New("No text generation provider is available. Enable a provider that can generate text in Settings → Providers.")
	}
	return preferred, preferred, nil
}

func unsupportedGuideDriver(driver, id string) error {
	labels := map[string]string{"cursor": "Cursor", "opencode": "OpenCode", "grok": "Grok", "muse": "Muse Code", "pi": "Pi", "antigravity": "Antigravity", "acpRegistry": "ACP Registry"}
	if label := labels[driver]; label != "" {
		return fmt.Errorf("%s cannot investigate a checkout read-only. Choose another review guide model, or source control writer model when none is set.", label)
	}
	if driver == "fx" {
		return errors.New("fx does not provide application text generation.")
	}
	if driver == "kiro" {
		return errors.New("Kiro does not provide application text generation.")
	}
	return fmt.Errorf("No provider instance registered for id '%s'.", id)
}
