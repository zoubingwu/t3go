package server

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"github.com/tailscale/hujson"
)

type agentConfigFile struct{ agent, driver, path string }

var mcpImportRef = regexp.MustCompile(`^(?:(?:Bearer|Basic|Token) )?\$\{(?:env:)?[A-Za-z_][A-Za-z0-9_]*\}$`)

func findAgentMcpServers() object {
	home, _ := os.UserHomeDir()
	dir := func(key, fallback string) string {
		if path := strings.TrimSpace(os.Getenv(key)); path != "" {
			return path
		}
		return filepath.Join(home, fallback)
	}
	tilde := func(path string) string {
		if path == home || strings.HasPrefix(path, home+string(filepath.Separator)) {
			return "~" + strings.TrimPrefix(path, home)
		}
		return path
	}
	files := []agentConfigFile{
		{"Claude", "claudeAgent", filepath.Join(dir("CLAUDE_CONFIG_DIR", ""), ".claude.json")},
		{"Codex", "codex", filepath.Join(dir("CODEX_HOME", ".codex"), "config.toml")},
		{"Kiro", "kiro", filepath.Join(home, ".kiro", "settings", "mcp.json")},
		{"Antigravity", "antigravity", filepath.Join(home, ".gemini", "antigravity", "mcp_config.json")},
		{"fx", "fx", filepath.Join(dir("FX_HOME", ".fx"), "mcp.json")},
	}
	servers := []object{}
	index := map[string]object{}
	for _, file := range files {
		data, err := os.ReadFile(file.path)
		if err != nil {
			continue
		}
		var config object
		field := "mcpServers"
		if file.driver == "codex" {
			field = "mcp_servers"
			err = toml.Unmarshal(data, &config)
		} else {
			data, err = hujson.Standardize(data)
			if err == nil {
				err = json.Unmarshal(data, &config)
			}
		}
		if err != nil {
			continue
		}
		scan := func(entries object, project string) {
			for _, name := range slices.Sorted(maps.Keys(entries)) {
				entry := asObject(entries[name])
				row := discoverMcpEntry(name, entry, file.driver == "codex")
				if row == nil {
					continue
				}
				source := object{"agent": file.agent, "driver": file.driver, "file": tilde(file.path)}
				if project != "" {
					source["project"] = tilde(project)
				}
				if entry["disabled"] == true || entry["enabled"] == false {
					source["disabled"] = true
				}
				key := jsonValue([]any{name, row["transport"], row["unsupported"]})
				if found := index[key]; found != nil {
					found["sources"] = append(found["sources"].([]object), source)
					dropped := found["dropped"].([]string)
					for _, k := range row["dropped"].([]string) {
						if !slices.Contains(dropped, k) {
							dropped = append(dropped, k)
						}
					}
					found["dropped"] = dropped
				} else {
					row["sources"] = []object{source}
					index[key] = row
					servers = append(servers, row)
				}
			}
		}
		scan(asObject(config[field]), "")
		if file.driver == "claudeAgent" {
			projects := asObject(config["projects"])
			for _, folder := range slices.Sorted(maps.Keys(projects)) {
				scan(asObject(asObject(projects[folder])[field]), folder)
			}
		}
	}
	return object{"servers": servers}
}

func discoverMcpEntry(name string, e object, codex bool) object {
	if e == nil {
		return nil
	}
	known := strings.Fields("type command args env url serverUrl httpUrl headers enabled disabled")
	if codex {
		known = strings.Fields("command args env env_vars url bearer_token_env_var http_headers env_http_headers enabled")
	}
	dropped, missing := []string{}, []string{}
	for _, key := range slices.Sorted(maps.Keys(e)) {
		if !slices.Contains(known, key) {
			dropped = append(dropped, key)
		}
	}
	vars := func(field, label string) []object {
		items := []object{}
		for _, key := range slices.Sorted(maps.Keys(asObject(e[field]))) {
			v, ok := asObject(e[field])[key].(string)
			if !ok {
				continue
			}
			ref := mcpImportRef.MatchString(v)
			if !ref {
				v = ""
				missing = append(missing, key+label)
			}
			items = append(items, object{"name": key, "value": v, "sensitive": !ref})
		}
		return items
	}
	add := func(values []object, key, v string, header bool) []object {
		for _, row := range values {
			n := rawString(row, "name")
			if n == key || header && strings.EqualFold(n, key) {
				return values
			}
		}
		return append(values, object{"name": key, "value": v, "sensitive": false})
	}
	row := object{"name": name, "dropped": dropped}
	if command, ok := e["command"].(string); ok {
		if strings.TrimSpace(command) == "" {
			return nil
		}
		args := []string{}
		for _, v := range arrayField(e, "args") {
			if arg, ok := v.(string); ok {
				args = append(args, arg)
			}
		}
		env := vars("env", "")
		if codex {
			for _, v := range arrayField(e, "env_vars") {
				if key, ok := v.(string); ok {
					env = add(env, key, "${"+key+":-}", false)
				}
			}
		}
		row["transport"] = object{"type": "stdio", "command": strings.TrimSpace(command), "args": args, "env": env}
	} else {
		url := rawString(e, "url")
		if !codex && url == "" {
			url = rawString(e, "serverUrl")
			if url == "" {
				url = rawString(e, "httpUrl")
			}
		}
		if strings.TrimSpace(url) == "" {
			return nil
		}
		if e["type"] == "sse" && !codex {
			row["unsupported"] = "sse"
		} else {
			var headers []object
			if codex {
				headers = vars("http_headers", " header")
				if key := rawString(e, "bearer_token_env_var"); key != "" {
					headers = add(headers, "Authorization", "Bearer ${"+key+"}", true)
				}
				for _, key := range slices.Sorted(maps.Keys(asObject(e["env_http_headers"]))) {
					if env, ok := asObject(e["env_http_headers"])[key].(string); ok {
						headers = add(headers, key, "${"+env+":-}", true)
					}
				}
			} else {
				headers = vars("headers", " header")
			}
			row["transport"] = object{"type": "http", "url": strings.TrimSpace(url), "headers": headers}
		}
	}
	row["valuesToEnter"] = missing
	return row
}
