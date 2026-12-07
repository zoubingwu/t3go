package server

import (
	"context"
	_ "embed"
	"maps"
	"reflect"
	"strings"
)

//go:embed mcp_environment_settings_tools.json
var mcpEnvironmentSettingsSchemas []byte

func environmentPreferences(settings object) object {
	style := maps.Clone(asObject(settings["sourceControlWritingStyle"]))
	if style == nil {
		style = object{}
	}
	text := []rune(rawString(style, "customInstructions"))
	style["customInstructions"] = string(text[:min(len(text), 4000)])
	style["truncated"] = len(text) > 4000
	r := object{"newWorktreesStartFromOrigin": settings["newWorktreesStartFromOrigin"], "enableProviderUpdateChecks": settings["enableProviderUpdateChecks"], "backgroundActivity": object{"profile": asObject(settings["backgroundActivity"])["profile"]}, "sourceControlWritingStyle": style}
	if settings["defaultThreadEnvMode"] != nil {
		r["defaultThreadEnvMode"] = settings["defaultThreadEnvMode"]
	}
	return r
}

func applyEnvironmentPreferences(raw, patch, standard object) {
	set := func(k string, v any) {
		if reflect.DeepEqual(v, standard[k]) {
			delete(raw, k)
		} else {
			raw[k] = v
		}
	}
	for _, k := range []string{"defaultThreadEnvMode", "enableProviderUpdateChecks", "newWorktreesStartFromOrigin"} {
		if v, ok := patch[k]; ok {
			set(k, v)
		}
	}
	if p := asObject(patch["sourceControlWritingStyle"]); p != nil {
		style := maps.Clone(asObject(raw["sourceControlWritingStyle"]))
		if style == nil {
			style = object{}
		}
		for k, v := range p {
			if k == "customInstructions" {
				v = strings.Trim(rawString(p, k), jsWhitespace)
			}
			if asObject(standard["sourceControlWritingStyle"])[k] == v {
				delete(style, k)
			} else {
				style[k] = v
			}
		}
		setSparseMap(raw, "sourceControlWritingStyle", style)
	}
	applyBackgroundSettings(raw, patch, standard)
}

func (s *Server) mcpEnvironmentSettings(ctx context.Context, caller mcpCaller, name string, args object) object {
	var settings object
	var err error
	var result object
	if name == "t3_environment_read" {
		if _, _, refused := s.mcpLinkCaller(ctx, caller, false); refused != nil {
			return mcpQueueError(refused)
		}
		settings, err = s.settings()
		if err == nil {
			result = s.descriptor()
			result["preferences"] = environmentPreferences(settings)
		}
	} else {
		if denied := s.checkEnvironmentWrite(ctx, caller, false); denied != nil {
			return denied
		}
		var denied object
		settings, err = s.changeSettings(func(raw object) error {
			denied = s.checkEnvironmentWrite(ctx, caller, false)
			if denied != nil {
				return context.Canceled
			}
			if err := s.checkManagedPatch(args); err != nil {
				return err
			}
			standard, err := s.policy.settingsWriteDefaults()
			if err != nil {
				return err
			}
			applyEnvironmentPreferences(raw, args, standard)
			return nil
		})
		if denied != nil {
			return denied
		}
		if err == nil {
			result = environmentPreferences(settings)
		}
	}
	if err != nil {
		return mcpQueueError(err)
	}
	return mcpToolResult(mcpResultJSON(storageContracts.Roots["peer-result:"+name], result))
}
