package server

import (
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

func (s *Server) terminalProviderEnvironment(r *terminalInput, id string) error {
	if id == "" {
		return nil
	}
	settings, e := readSettingsData(s.settingsPath())
	if e != nil {
		return &rpcFailure{object{"_tag": "TerminalProviderEnvironmentError", "providerInstanceId": id, "cause": namedCause("Error", e.Error(), nil)}}
	}
	instances, _ := settings["providerInstances"].(object)
	instance, ok := instances[id].(object)
	if !ok {
		switch id {
		case "codex", "claudeAgent", "cursor", "grok", "fx", "opencode", "antigravity", "kiro", "pi", "muse":
			return nil
		}
		return &rpcFailure{object{"_tag": "TerminalProviderInstanceNotFoundError", "providerInstanceId": id}}
	}
	if r.vars == nil {
		r.vars = map[string]string{}
	}
	variables, _ := instance["environment"].([]any)
	for _, raw := range variables {
		v, _ := raw.(object)
		name := str(v, "name")
		value, ok := v["value"].(string)
		if !ok || v["secret"] != nil || !terminalVarName.MatchString(name) {
			continue
		}
		if runtime.GOOS == "windows" {
			name = strings.ToUpper(name)
			for key := range r.vars {
				if strings.EqualFold(key, name) {
					delete(r.vars, key)
				}
			}
		}
		r.vars[name] = value
	}
	config, _ := instance["config"].(object)
	home := str(config, "homePath")
	switch str(instance, "driver") {
	case "codex":
		if v := str(config, "shadowHomePath"); v != "" {
			home = v
		}
		if home != "" {
			r.vars["CODEX_HOME"] = absDir(expandHome(home))
		}
	case "claudeAgent":
		if home != "" {
			r.vars["CLAUDE_CONFIG_DIR"] = absDir(expandHome(home))
		}
	}
	return nil
}
func stripTerminalAppImage(env map[string]string) {
	_, img := env["APPIMAGE"]
	app, dir := env["APPDIR"]
	if !img && !dir {
		return
	}
	for _, k := range []string{"APPIMAGE", "APPDIR", "ARGV0", "OWD"} {
		delete(env, k)
	}
	app = strings.TrimRight(app, "/")
	if app == "" {
		return
	}
	for _, k := range []string{"PATH", "LD_LIBRARY_PATH", "XDG_DATA_DIRS", "GSETTINGS_SCHEMA_DIR"} {
		s, ok := env[k]
		if !ok {
			continue
		}
		if k == "LD_LIBRARY_PATH" {
			s = strings.ReplaceAll(s, ";", ":")
		}
		parts := strings.Split(s, ":")
		n := len(parts)
		parts = slices.DeleteFunc(parts, func(v string) bool { return app == v || strings.HasPrefix(v, app+"/") })
		if len(parts) == n {
			continue
		}
		switch {
		case len(parts) == 0:
			delete(env, k)
		case len(parts) == 1 && parts[0] == "":
			env[k] = ":"
		default:
			env[k] = strings.Join(parts, ":")
		}
	}
}
func terminalShellPath(name, cwd, search string) (string, bool) {
	if strings.Contains(name, "/") {
		if !filepath.IsAbs(name) {
			name = filepath.Join(cwd, name)
		}
		return name, true
	}
	for _, dir := range strings.Split(search, ":") {
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(cwd, dir)
		}
		full := filepath.Join(dir, name)
		if executableTerminalFile(full) {
			return full, true
		}
	}
	return "", false
}
