package server

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

var mcpNamePattern = regexp.MustCompile("^[a-z][a-z0-9_-]{0,47}$")

func validMcpName(name string) bool {
	return name != "t3-code" && name != "t3-code-direct" && mcpNamePattern.MatchString(name)
}

type mcpVariable struct {
	owner, server, kind, name string
	value                     object
}

func (v mcpVariable) slot(server, name string) string {
	enc := func(v string) string { return base64.RawURLEncoding.EncodeToString([]byte(v)) }
	owner := "env"
	if v.owner != "" {
		owner = "project-" + enc(v.owner)
	}
	return "mcp-" + owner + "-" + enc(server) + "-" + v.kind + "-" + enc(name)
}
func eachMcpVariable(settings object, visit func(mcpVariable)) {
	servers := func(owner string, entries object) {
		for name, v := range entries {
			tr := asObject(asObject(v)["transport"])
			kind, field := "env", "env"
			if tr["type"] == "http" {
				kind, field = "header", "headers"
			}
			for _, entry := range providerRows(tr[field]) {
				visit(mcpVariable{owner, name, kind, rawString(entry, "name"), entry})
			}
			if secret := asObject(asObject(tr["oauth"])["clientSecret"]); secret != nil {
				visit(mcpVariable{owner, name, "oauth", "clientSecret", secret})
			}
		}
	}
	servers("", asObject(settings["mcpServers"]))
	for project, entry := range asObject(settings[projectOverrides]) {
		servers(project, asObject(asObject(entry)["mcpServers"]))
	}
}

func (s *Server) planMcpSecrets(old, raw object, changes map[string]settingsSlotChange) error {
	saved := map[string]object{}
	eachMcpVariable(old, func(v mcpVariable) {
		if v.value["sensitive"] == true {
			saved[v.slot(v.server, v.name)] = v.value
		}
	})
	kept := map[string]bool{}
	var err error
	eachMcpVariable(raw, func(v mcpVariable) {
		if err != nil {
			return
		}
		x := v.value
		was := asObject(x["storedAs"])
		redacted := x["valueRedacted"] == true
		delete(x, "storedAs")
		delete(x, "valueRedacted")
		if x["sensitive"] != true {
			return
		}
		slot := v.slot(v.server, v.name)
		if value := rawString(x, "value"); value != "" {
			changes[slot] = settingsSlotChange{value: []byte(value), op: "write-secret"}
		} else if redacted {
			from := slot
			if was != nil {
				variable := rawString(was, "variable")
				if v.kind == "oauth" {
					variable = v.name
				}
				from = v.slot(rawString(was, "server"), variable)
			}
			previous := saved[from]
			if previous == nil {
				return
			}
			if value := rawString(previous, "value"); value != "" {
				changes[slot] = settingsSlotChange{value: []byte(value), op: "write-secret"}
			} else if from != slot {
				var data []byte
				data, err = s.readSlot(from)
				if data == nil || err != nil {
					return
				}
				changes[slot] = settingsSlotChange{value: data, op: "write-secret"}
			}
		} else {
			return
		}
		kept[slot] = true
		x["value"] = ""
		x["valueRedacted"] = true
	})
	for slot := range saved {
		if !kept[slot] {
			changes[slot] = settingsSlotChange{op: "remove-stale-secret"}
		}
	}
	return err
}

func (s *Server) agentToolSettings(thread object) (object, object, error) {
	s.hostFiles.RLock()
	defer s.hostFiles.RUnlock()
	settings, err := s.readEffectiveSettings()
	if err != nil {
		return nil, nil, err
	}
	project := rawString(thread, "projectId")
	eachMcpVariable(settings, func(v mcpVariable) {
		if err != nil || v.owner != "" && v.owner != project || v.value["sensitive"] != true || v.value["valueRedacted"] != true || rawString(v.value, "value") != "" {
			return
		}
		var b []byte
		b, err = s.readSlot(v.slot(v.server, v.name))
		if len(b) > 0 {
			v.value["value"] = string(b)
			delete(v.value, "valueRedacted")
		}
	})
	if err != nil {
		return nil, nil, err
	}
	return resolvedTools(settings, project, asObject(thread["toolOverrides"]))
}

func resolvedTools(settings object, project string, thread object) (object, object, error) {
	servers := object{}
	skills := object{}
	for _, v := range arrayField(settings, "disabledSkills") {
		if name, ok := v.(string); ok {
			skills[strings.ToLower(name)] = false
		}
	}
	p := asObject(asObject(settings[projectOverrides])[project])
	for name, v := range asObject(p["disabledSkills"]) {
		skills[strings.ToLower(name)] = v != true
	}
	add := func(entries object, owner string) {
		for name, v := range entries {
			if !validMcpName(name) {
				continue
			}
			entry := asObject(v)
			transport := asObject(entry["transport"])
			row := asObject(servers[name])
			if transport != nil {
				row = object{"definedBy": owner, "transport": transport}
				servers[name] = row
			}
			if row != nil {
				row["settingsEnabled"] = entry["enabled"] != false
				row["enabled"] = row["settingsEnabled"]
			}
		}
	}
	add(asObject(settings["mcpServers"]), "settings")
	add(asObject(p["mcpServers"]), "project")
	for name, v := range asObject(thread["mcpServers"]) {
		if row := asObject(servers[name]); row != nil {
			row["enabled"] = v
		}
	}
	for name, v := range asObject(thread["skills"]) {
		skills[strings.ToLower(name)] = v
	}
	return servers, skills, nil
}

func toolVariables(tr object, key string) object {
	out := object{}
	for _, v := range providerRows(tr[key]) {
		if v["valueRedacted"] != true || rawString(v, "value") != "" {
			out[rawString(v, "name")] = rawString(v, "value")
		}
	}
	return out
}

func (s *Server) listAgentTools(ctx context.Context, input object) (object, error) {
	project := rawString(input, "projectId")
	var thread object
	var cwd string
	if id := rawString(input, "threadId"); id != "" {
		t, err := threadRow(s.exportReaders, id)
		if err != nil {
			detail := "No orchestration projection exists for thread " + id + "."
			cause := namedCause("OrchestratorProjectionError", "Failed to load orchestration projection for thread "+id+".", namedCause("ProjectionStoreThreadNotFoundError", detail, nil))
			if !errors.Is(err, sql.ErrNoRows) {
				cause = sqliteFailure(err)
			}
			return nil, &rpcFailure{object{"_tag": "AgentToolsListError", "message": "Couldn't read thread " + id + ".", "cause": cause}}
		}
		thread = t
		project = rawString(t, "projectId")
		cwd = rawString(t, "worktreePath")
	}
	if cwd == "" && project != "" {
		p, _ := projectFrom(s.exportReaders, project)
		cwd = rawString(p, "workspaceRoot")
	}
	settings, err := s.settings()
	if err != nil {
		return nil, err
	}
	override := asObject(thread["toolOverrides"])
	servers, disabled, _ := resolvedTools(settings, project, override)
	_, inherited, _ := resolvedTools(settings, project, nil)
	list := []object{}
	for _, name := range slices.Sorted(maps.Keys(servers)) {
		entry := asObject(servers[name])
		tr := asObject(entry["transport"])
		summary := rawString(tr, "url")
		if tr["type"] == "stdio" {
			args := []string{rawString(tr, "command")}
			for _, v := range arrayField(tr, "args") {
				if arg, ok := v.(string); ok {
					args = append(args, arg)
				}
			}
			summary = strings.Join(args, " ")
		}
		list = append(list, object{"name": name, "summary": summary, "definedBy": entry["definedBy"], "settingsEnabled": entry["settingsEnabled"], "enabled": entry["enabled"]})
	}
	rows, err := s.refreshProviderRegistry(ctx, nil, false)
	if err != nil {
		return nil, err
	}
	byName := map[string]object{}
	for _, p := range rows {
		skills := providerRows(p["skills"])
		id := rawString(p, "instanceId")
		if cwd != "" && p["enabled"] == true {
			current, e := s.refreshProviderRegistry(ctx, object{"instanceId": id, "cwd": cwd}, false)
			if e != nil {
				return nil, e
			}
			for _, r := range current {
				if r["instanceId"] == id {
					for _, snap := range providerRows(r["workspaceSnapshots"]) {
						if snap["cwd"] == cwd {
							skills = providerRows(snap["skills"])
							break
						}
					}
					break
				}
			}
		}
		for _, skill := range skills {
			if skill["enabled"] != true {
				continue
			}
			name := rawString(skill, "name")
			key := strings.ToLower(name)
			row := byName[key]
			if row == nil {
				row = object{"name": name, "settingsEnabled": inherited[key] != false, "enabled": disabled[key] != false, "providers": []string{}}
				if desc := skill["description"]; desc != nil {
					row["description"] = desc
				}
				byName[key] = row
			}
			ids := row["providers"].([]string)
			if !slices.Contains(ids, id) {
				row["providers"] = append(ids, id)
			}
		}
	}
	skills := []object{}
	for _, name := range slices.Sorted(maps.Keys(byName)) {
		skills = append(skills, byName[name])
	}
	return object{"mcpServers": list, "skills": skills}, nil
}

func (c sidebarCommand) changeToolOverrides(tx *sql.Tx, t, input object, ts string) ([]threadChange, string, error) {
	next := asObject(input["toolOverrides"])
	old := asObject(t["toolOverrides"])
	changed := !maps.Equal(asObject(old["skills"]), asObject(next["skills"])) || !maps.Equal(asObject(old["mcpServers"]), asObject(next["mcpServers"]))
	if changed {
		busy, err := threadBusy(tx, c.thread)
		if err != nil {
			return nil, "", err
		}
		if busy {
			return nil, "Tools can change once the thread's current work finishes.", nil
		}
	}
	t["toolOverrides"] = next
	batch := []threadChange{{"thread.tool-overrides-updated", ts, t, changeMeta(nil, nil, t["providerInstanceId"], nil), t}}
	if !changed {
		return batch, "", nil
	}
	return c.detachForSettings(tx, batch, "Tools changed.", ts)
}

func providerMcpServer(tr object, driver string) object {
	var cfg object
	if tr["type"] == "stdio" {
		args := arrayField(tr, "args")
		if args == nil {
			args = []any{}
		}
		cfg = object{"type": "stdio", "command": tr["command"], "args": args, "env": toolVariables(tr, "env")}
	} else {
		cfg = object{"type": "http", "url": tr["url"], "headers": toolVariables(tr, "headers")}
		idKey, secretKey := "clientId", "clientSecret"
		if driver == "codex" {
			idKey, secretKey = "client_id", "client_secret"
			cfg["http_headers"] = cfg["headers"]
			delete(cfg, "headers")
		}
		if auth := asObject(tr["oauth"]); auth != nil {
			o := object{idKey: auth["clientId"]}
			if v := rawString(asObject(auth["clientSecret"]), "value"); v != "" {
				o[secretKey] = v
			}
			cfg["oauth"] = o
		}
	}
	if driver == "codex" {
		delete(cfg, "type")
	}
	return cfg
}
func (s *Server) sessionTools(thread object, driver, token string) (object, []string, error) {
	servers, skills, err := s.agentToolSettings(thread)
	if err != nil {
		return nil, nil, err
	}
	cfg := object{}
	settings, err := s.settings()
	if err != nil {
		return nil, nil, err
	}
	gateway := settings["mcpGatewayEnabled"] == true
	routes := map[string]gatewayService{}
	for name, e := range servers {
		entry := asObject(e)
		if entry["enabled"] == true {
			if tr, ok := expandMcpTransport(asObject(entry["transport"])); ok {
				if gateway && tr["type"] == "http" {
					g := gatewayService{name: name, tr: tr}
					l := s.gatewayLock(g)
					l.Lock()
					grant := s.heldGatewayGrant(g, l)
					l.Unlock()
					expires, _ := grant["expiresAt"].(float64)
					if token != "" && grant != nil && (expires == 0 || expires > float64(time.Now().UnixMilli()) || rawString(grant, "refreshToken") != "") {
						routes[name] = g
						tr = object{"type": "http", "url": s.mcpEndpoint + "/up/" + name, "headers": []object{{"name": "Authorization", "value": "Bearer " + token}}}
					} else if oauth := asObject(tr["oauth"]); oauth != nil {
						delete(oauth, "clientSecret")
					}
				}
				cfg[name] = providerMcpServer(tr, driver)
			}
		}
	}
	if token != "" {
		s.mcpThreads.bindGateway(token, routes)
	}
	var disabled []string
	for _, name := range slices.Sorted(maps.Keys(skills)) {
		if skills[name] == false {
			disabled = append(disabled, name)
		}
	}
	return cfg, disabled, nil
}

var mcpEnvironmentRef = regexp.MustCompile(`\$\{(?:env:)?([a-zA-Z_][a-zA-Z0-9_]*)(?::-([^}]*))?\}`)

func expandMcpTransport(tr object) (object, bool) {
	ok := true
	expand := func(value string) string {
		return mcpEnvironmentRef.ReplaceAllStringFunc(value, func(ref string) string {
			m := mcpEnvironmentRef.FindStringSubmatchIndex(ref)
			v, exists := os.LookupEnv(ref[m[2]:m[3]])
			if v == "" && m[4] >= 0 {
				return ref[m[4]:m[5]]
			}
			if !exists {
				ok = false
			}
			return v
		})
	}
	tr = cloneManagedSettings(tr)
	key, vars := "command", "env"
	if tr["type"] == "http" {
		key, vars = "url", "headers"
	}
	tr[key] = expand(rawString(tr, key))
	for i, v := range arrayField(tr, "args") {
		if value, valid := v.(string); valid {
			arrayField(tr, "args")[i] = expand(value)
		}
	}
	for _, v := range providerRows(tr[vars]) {
		v["value"] = expand(rawString(v, "value"))
	}
	if oauth := asObject(tr["oauth"]); oauth != nil {
		oauth["clientId"] = expand(rawString(oauth, "clientId"))
		if secret := asObject(oauth["clientSecret"]); secret != nil {
			secret["value"] = expand(rawString(secret, "value"))
		}
	}
	return tr, ok
}
