package server

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"maps"
	"slices"
)

//go:embed mcp_server_management_tools.json
var mcpServerManagementSchemas []byte

func mcpServerScope(raw object, project string) object {
	if project == "" {
		return asObject(raw["mcpServers"])
	}
	return asObject(asObject(asObject(raw[projectOverrides])[project])["mcpServers"])
}
func mcpStoredValue(v object) bool {
	return v["sensitive"] == true && (rawString(v, "value") != "" || v["valueRedacted"] == true)
}
func mcpPublicValue(v object) any {
	if v["sensitive"] == true {
		return object{"stored": mcpStoredValue(v)}
	}
	return rawString(v, "value")
}
func mcpServersView(entries object) object {
	servers := object{}
	for name, v := range entries {
		entry := asObject(v)
		out := object{"enabled": entry["enabled"]}
		servers[name] = out
		tr := asObject(entry["transport"])
		if tr == nil {
			continue
		}
		key := "headers"
		if tr["type"] == "stdio" {
			out["command"], out["args"] = tr["command"], tr["args"]
			key = "env"
		} else {
			out["url"] = tr["url"]
			if oauth := asObject(tr["oauth"]); oauth != nil {
				pub := object{"clientId": oauth["clientId"]}
				if secret := asObject(oauth["clientSecret"]); secret != nil {
					pub["clientSecret"] = mcpPublicValue(secret)
				}
				out["oauth"] = pub
			}
		}
		values := object{}
		for _, row := range arrayField(tr, key) {
			variable := asObject(row)
			values[rawString(variable, "name")] = mcpPublicValue(variable)
		}
		out[key] = values
	}
	return object{"servers": servers}
}
func (s *Server) mcpManageServers(ctx context.Context, caller mcpCaller, tool string, args object) object {
	write := tool == "t3_mcp_server_update"
	thread, _, refusal := s.mcpLinkCaller(ctx, caller, write)
	if refusal != nil {
		return mcpQueueError(refusal)
	}
	if write {
		if deny := s.checkEnvironmentWrite(ctx, caller, false); deny != nil {
			return deny
		}
	}
	project := rawString(args, "projectId")
	if project != "" {
		p, err := projectFrom(s.exportReaders, project)
		if errors.Is(err, sql.ErrNoRows) || err == nil && p["deletedAt"] != nil {
			return mcpToolFailure("invalid_request", "The project was not found.")
		}
		if err != nil {
			return mcpQueueError(err)
		}
	}
	var settings object
	var err error
	if !write {
		settings, err = s.settings()
	} else {
		name := rawString(args, "name")
		key := "mcpServers"
		if project != "" {
			key = projectOverrides
		}
		var fail object
		settings, err = s.changeSettings(object{key: object{}}, func(raw object) error {
			if fail = s.checkEnvironmentWrite(ctx, caller, false); fail != nil {
				return context.Canceled
			}
			entries := maps.Clone(mcpServerScope(raw, project))
			if entries == nil {
				entries = object{}
			}
			if input := asObject(args["server"]); input != nil {
				entry, e := s.mcpServerEntry(input, asObject(entries[name]), project, rawString(thread, "projectId"), asObject(raw["mcpServers"])[name] != nil)
				if e != nil {
					fail = mcpToolFailure("invalid_request", e.Error())
					return e
				}
				entries[name] = entry
			} else {
				delete(entries, name)
			}
			if project == "" {
				setSparseMap(raw, key, entries)
			} else {
				overrides := asObject(raw[projectOverrides])
				if overrides == nil {
					overrides = object{}
				}
				entry := asObject(overrides[project])
				if entry == nil {
					entry = object{}
				}
				setSparseMap(entry, "mcpServers", entries)
				setSparseMap(overrides, project, entry)
				setSparseMap(raw, projectOverrides, overrides)
			}
			return nil
		})
		if fail != nil {
			return fail
		}
	}
	if err != nil {
		return mcpQueueError(err)
	}
	return mcpToolResult(mcpResultJSON(storageContracts.Roots["peer-result:"+tool], mcpServersView(mcpServerScope(settings, project))))
}
func (s *Server) mcpServerEntry(input, previous object, project, callerProject string, inherited bool) (object, error) {
	enabled := true
	if b, ok := input["enabled"].(bool); ok {
		enabled = b
	}
	entry := object{"enabled": enabled}
	command, url := input["command"], input["url"]
	if project != "" && command == nil && url == nil {
		if input["args"] != nil || input["env"] != nil || input["headers"] != nil {
			return nil, errors.New("Give `command` or `url`, or only `enabled` to switch the environment's.")
		}
		if !inherited {
			return nil, errors.New("The environment has no server by that name to switch.")
		}
		return entry, nil
	}
	if (command == nil) == (url == nil) {
		return nil, errors.New("Give either `command` or `url`.")
	}
	if command != nil && input["headers"] != nil {
		return nil, errors.New("`headers` go with `url`.")
	}
	if url != nil && (input["args"] != nil || input["env"] != nil) {
		return nil, errors.New("`args` and `env` go with `command`.")
	}
	if command != nil && input["oauth"] != nil {
		return nil, errors.New("`oauth` goes with `url`.")
	}
	key := "headers"
	tr := object{"type": "http", "url": url}
	if command != nil {
		key = "env"
		a := arrayField(input, "args")
		if a == nil {
			a = []any{}
		}
		tr = object{"type": "stdio", "command": command, "args": a}
	}
	entry["transport"] = tr
	prior := asObject(previous["transport"])
	stored := map[string]bool{}
	if prior["type"] == tr["type"] {
		for _, v := range arrayField(prior, key) {
			varRow := asObject(v)
			stored[rawString(varRow, "name")] = mcpStoredValue(varRow)
		}
	}
	fields := asObject(input[key])
	oauth := asObject(input["oauth"])
	secret := oauth["clientSecret"]
	validate := func(v any, saved bool, msg string) error {
		ref := asObject(v)
		if ref["stored"] == true && !saved {
			return errors.New(msg)
		}
		if ref["secretRef"] != nil && callerProject == "" {
			return errors.New("A `secretRef` can only be used from the thread that asked for it.")
		}
		return nil
	}
	names := slices.Sorted(maps.Keys(fields))
	for _, name := range names {
		if e := validate(fields[name], stored[name], "No secret is stored for "+name+"."); e != nil {
			return nil, e
		}
	}
	if e := validate(secret, prior["type"] == "http" && mcpStoredValue(asObject(asObject(prior["oauth"])["clientSecret"])), "No OAuth client secret is stored for this server."); e != nil {
		return nil, e
	}
	resolve := func(v any) (object, error) {
		if str, ok := v.(string); ok {
			return object{"value": str, "sensitive": false}, nil
		}
		ref := asObject(v)
		if ref["stored"] == true {
			return object{"value": "", "sensitive": true, "valueRedacted": true}, nil
		}
		str, err := s.consumeTaskSecret(rawString(ref, "secretRef"), callerProject)
		return object{"value": rawString(ref, "prefix") + str, "sensitive": true}, err
	}
	variables := []any{}
	for _, name := range names {
		v, e := resolve(fields[name])
		if e != nil {
			return nil, e
		}
		v["name"] = name
		variables = append(variables, v)
	}
	tr[key] = variables
	if oauth != nil {
		out := object{"clientId": oauth["clientId"]}
		if secret != nil {
			v, e := resolve(secret)
			if e != nil {
				return nil, e
			}
			out["clientSecret"] = v
		}
		tr["oauth"] = out
	}
	return entry, nil
}
