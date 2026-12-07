package server

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Match the provider driver's tokenization without interpreting shell expansions.
func providerArgs(text string) []string {
	chars := []rune(text)
	var args []string
	var word strings.Builder
	var quote rune
	quoted := false
	flush := func() {
		if word.Len() > 0 || quoted {
			args = append(args, word.String())
			word.Reset()
			quoted = false
		}
	}
	for i := 0; i < len(chars); i++ {
		c := chars[i]
		var next rune
		if i+1 < len(chars) {
			next = chars[i+1]
		}
		switch {
		case quote != 0 && c == quote:
			quote = 0
		case quote == '"' && c == '\\' && strings.ContainsRune("\"\\$`", next):
			i++
			word.WriteRune(next)
		case quote != 0:
			word.WriteRune(c)
		case c == '\'' || c == '"':
			quote = c
			quoted = true
		case strings.ContainsRune(" \t\n\r\f\v", c):
			flush()
		case c == '\\' && (strings.ContainsRune(jsWhitespace, next) || next == '\'' || next == '"'):
			i++
			word.WriteRune(next)
		default:
			word.WriteRune(c)
		}
	}
	flush()
	return args
}

func claudeSettingsArg(text string) (string, bool) {
	value, found := claudeLaunchArg(text, "settings")
	return strings.Trim(value, jsWhitespace), found
}

func claudeLaunchArg(text, option string) (string, bool) {
	args := providerArgs(text)
	var value string
	var found bool
	for i := 0; i < len(args); i++ {
		token := args[i]
		if token == "--" {
			break
		}
		name, flag := strings.CutPrefix(token, "--")
		if !flag {
			continue
		}
		key, v, inline := strings.Cut(name, "=")
		if !inline && i+1 < len(args) && (key == "append-system-prompt" || !strings.HasPrefix(args[i+1], "--")) {
			i++
			v = args[i]
		}
		if key == option {
			value, found = v, true
		}
	}
	return value, found
}

func readClaudeModeFile(path string, strict bool) (object, bool) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, true
	}
	if err != nil || !info.Mode().IsRegular() {
		return nil, false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	return decodeClaudeModeFile(bytes.TrimPrefix(raw, []byte{0xef, 0xbb, 0xbf}), strict)
}

func decodeClaudeModeFile(raw []byte, strict bool) (object, bool) {
	var doc object
	if !strict {
		raw = lenientJSON(raw)
	}
	if json.Unmarshal(raw, &doc) != nil || doc == nil {
		return nil, false
	}
	if strict {
		for _, key := range []string{"model", "agent", "apiKeyHelper", "proxyAuthHelper", "awsCredentialExport", "awsAuthRefresh", "gcpAuthRefresh", "processWrapper"} {
			if v, set := doc[key]; set {
				if _, ok := v.(string); !ok {
					return nil, false
				}
			}
		}
	}
	perms := asObject(doc["permissions"])
	if _, ok := doc["permissions"]; ok && perms == nil {
		return nil, false
	}
	for _, field := range []struct {
		doc object
		key string
	}{{doc, "disableAutoMode"}, {perms, "disableAutoMode"}, {perms, "disableBypassPermissionsMode"}} {
		v, ok := field.doc[field.key]
		if !ok {
			continue
		}
		if v != "disable" && (strict || v != false) {
			return nil, false
		}
	}
	return doc, true
}

func claudeAutoDisabled(doc object) bool {
	return doc["disableAutoMode"] == "disable" || asObject(doc["permissions"])["disableAutoMode"] == "disable"
}

func claudeManagedConfigDir() string {
	switch runtime.GOOS {
	case "darwin":
		return "/Library/Application Support/ClaudeCode"
	case "windows":
		return `C:\Program Files\ClaudeCode`
	default:
		return "/etc/claude-code"
	}
}

func claudePolicyHasValue(v any) bool {
	if doc, ok := v.(object); ok {
		for _, nested := range doc {
			if claudePolicyHasValue(nested) {
				return true
			}
		}
		return false
	}
	return true
}

// The SDK selects a populated remote tier before the machine tier unless it requests merging.
// T3 removes false-valued mode switches before passing the remote document to the SDK.
func claudeRemoteOverridesMachine(remote object) bool {
	if remote["managedSourcesBehavior"] == "merge" {
		return false
	}
	for key, v := range remote {
		switch key {
		case "managedSourcesBehavior", "wslInheritsWindowsSettings", "disableAutoMode":
			continue
		case "permissions":
			for k, setting := range asObject(v) {
				if (k == "disableAutoMode" || k == "disableBypassPermissionsMode") && setting == false {
					continue
				}
				if claudePolicyHasValue(setting) {
					return true
				}
			}
		default:
			if claudePolicyHasValue(v) {
				return true
			}
		}
	}
	return false
}

func claudeManagedMode(remote object) bool {
	if claudeAutoDisabled(remote) {
		return true
	}
	if claudeRemoteOverridesMachine(remote) {
		return false
	}
	dir := claudeManagedConfigDir()
	managed, _ := readClaudeModeFile(filepath.Join(dir, "managed-settings.json"), true)
	if claudeAutoDisabled(managed) {
		return true
	}
	entries, _ := os.ReadDir(filepath.Join(dir, "managed-settings.d"))
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".json") {
			continue
		}
		doc, _ := readClaudeModeFile(filepath.Join(dir, "managed-settings.d", name), true)
		if claudeAutoDisabled(doc) {
			return true
		}
	}
	return false
}

func claudeAutoLimit(cwd, home, launch string, custom bool) string {
	remote, ok := readClaudeModeFile(filepath.Join(home, "remote-settings.json"), false)
	if !ok {
		return ""
	}
	user, ok := readClaudeModeFile(filepath.Join(home, "settings.json"), !custom)
	if custom && !ok {
		return ""
	}
	launchDisabled := false
	if value, set := claudeSettingsArg(launch); set {
		if value == "" {
			return ""
		}
		var doc object
		if strings.HasPrefix(value, "{") {
			doc, ok = decodeClaudeModeFile([]byte(value), false)
		} else {
			file := resolveFrom(cwd, expandHome(value))
			doc, ok = readClaudeModeFile(file, false)
			ok = ok && doc != nil
		}
		if !ok {
			return ""
		}
		launchDisabled = claudeAutoDisabled(doc)
	}
	if claudeManagedMode(remote) {
		return "managed-settings"
	}
	if launchDisabled || claudeAutoDisabled(user) {
		return "user-settings"
	}
	for _, name := range []string{"settings.json", "settings.local.json"} {
		doc, _ := readClaudeModeFile(filepath.Join(cwd, ".claude", name), true)
		if claudeAutoDisabled(doc) {
			return "project-settings"
		}
	}
	return ""
}

func (s *Server) providerScanDirectory(settings object, cwd string) string {
	if _, err := os.Stat(cwd); !errors.Is(err, os.ErrNotExist) || !s.managedRestorePath(settings, cwd) {
		return cwd
	}
	rows, err := s.exportReaders.Query(`SELECT json_extract(t.payload_json,'$.worktreePath'), p.workspace_root
 FROM orchestration_v2_projection_threads t LEFT JOIN projection_projects p ON p.project_id=t.project_id AND p.deleted_at IS NULL
 WHERE t.deleted_at IS NULL
 AND CASE WHEN json_valid(t.payload_json) THEN lower(rtrim(replace(trim(json_extract(t.payload_json,'$.worktreePath')),'\','/'),'/')) END=lower(rtrim(replace(trim(?),'\','/'),'/'))
 AND json_extract(t.payload_json,'$.branch') IS NOT NULL
 ORDER BY t.archived_at IS NOT NULL,t.updated_at,t.thread_id`, cwd)
	if err != nil {
		return cwd
	}
	defer rows.Close()
	key := folderCompareKey(cwd)
	for rows.Next() {
		var worktree string
		var root sql.NullString
		if rows.Scan(&worktree, &root) != nil {
			break
		}
		if folderCompareKey(worktree) == key {
			if root.Valid {
				return root.String
			}
			break
		}
	}
	return cwd
}

func claudeConfigEnvironment(instance object) string {
	value := os.Getenv("CLAUDE_CONFIG_DIR")
	for _, entry := range arrayField(instance, "environment") {
		variable := asObject(entry)
		name := rawString(variable, "name")
		if runtime.GOOS == "windows" {
			name = strings.ToUpper(name)
		}
		if v, ok := variable["value"].(string); ok && name == "CLAUDE_CONFIG_DIR" {
			value = expandHome(v)
		}
	}
	return value
}

func (s *Server) providerModeLimits(input object) object {
	result := object{"limits": []object{}}
	settings, _ := s.runtimeSettings()
	id := rawString(input, "instanceId")
	provider := configuredProvider(settings, id)
	if provider.driver != "claudeAgent" {
		return result
	}
	inst := asObject(asObject(settings["providerInstances"])[id])
	cfg := asObject(inst["config"])
	custom := strings.Trim(rawString(cfg, "homePath"), jsWhitespace) != "" || claudeConfigEnvironment(inst) != os.Getenv("CLAUDE_CONFIG_DIR")
	reason := claudeAutoLimit(s.providerScanDirectory(settings, rawString(input, "cwd")), provider.key, rawString(cfg, "launchArgs"), custom)
	if reason != "" {
		result["limits"] = []object{{"mode": "auto", "reason": reason}}
	}
	return result
}
