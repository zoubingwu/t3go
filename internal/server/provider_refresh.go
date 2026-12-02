package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"time"

	"t3go/internal/codex"
)

// Native provider drivers supply their own health protocol once their executable is installed.
func probeOtherInstance(ctx context.Context, row, cfg object) {
	driver := rawString(row, "driver")
	executables := map[string]string{"claudeAgent": "claude", "cursor": "cursor-agent", "grok": "grok", "opencode": "opencode", "antigravity": "antigravity", "fx": "fx", "kiro": "kiro-cli", "muse": "muse", "pi": "pi"}
	binary := cmp.Or(rawString(cfg, "binaryPath"), executables[driver])
	row["status"] = "error"
	switch driver {
	case "claudeAgent":
		row["message"] = "Claude Agent CLI (`" + binary + "`) was not found on PATH."
	case "grok":
		row["message"] = "Grok CLI (`" + binary + "`) is not installed or not on PATH."
	case "opencode":
		row["message"] = "OpenCode CLI (`" + binary + "`) is not installed or not on PATH."
		row["usageLimits"] = object{"checkedAt": row["checkedAt"], "windows": []object{}, "unavailable": object{"reason": "probeFailed", "message": "OpenCode could not read workspace usage."}}
	case "fx":
		row["message"] = "fx is not installed or not on PATH."
	case "kiro":
		row["message"] = "Kiro CLI (`" + binary + "`) is not installed or not on PATH."
	case "muse":
		row["message"] = "Muse Code CLI (`" + binary + "`) was not found. Install Muse Code and run `muse login` on this T3 server host."
	case "pi":
		row["message"] = "Pi CLI (`" + binary + "`) is not installed or not on PATH. Install with `npm install -g --ignore-scripts @earendil-works/pi-coding-agent`."
	case "antigravity":
		row["message"] = "Antigravity ACP runtime is not installed. Install it in this environment's provider settings or set a custom ACP executable path. The Antigravity app, IDE, and CLI are separate installations."
	case "acpRegistry":
		row["status"], row["message"] = "warning", "Select an ACP Registry agent or configure a local ACP executable before starting a thread."
	case "cursor":
		row["installed"], row["auth"], row["message"] = true, object{"status": "unauthenticated", "canLogout": true}, "Sign in with Cursor or add CURSOR_API_KEY in provider settings."
		return
	}
	if binary == "" {
		return
	}
	location, err := exec.LookPath(expandHome(binary))
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	data, err := exec.CommandContext(ctx, location, "--version").Output()
	row["installed"], row["status"], row["message"] = true, "warning", "Provider health is unavailable."
	if err == nil {
		for _, word := range strings.Fields(string(data)) {
			if len(word) > 0 && word[0] >= '0' && word[0] <= '9' {
				row["version"] = word
				break
			}
		}
	}
}

func (s *Server) scanProviderWorkspace(ctx context.Context, settings object, rows map[string]object, id, cwd string, fresh bool) {
	if fresh {
		for other, row := range rows {
			if other == id {
				continue
			}
			snapshots := providerRows(row["workspaceSnapshots"])
			if !slices.ContainsFunc(snapshots, func(v object) bool { return v["cwd"] == cwd }) {
				continue
			}
			row = maps.Clone(row)
			row["workspaceSnapshots"] = slices.DeleteFunc(slices.Clone(snapshots), func(v object) bool { return v["cwd"] == cwd })
			rows[other] = row
		}
	}
	row := rows[id]
	if row["enabled"] != true || row["driver"] != "codex" {
		return
	}
	snapshots := providerRows(row["workspaceSnapshots"])
	for _, snap := range snapshots {
		if snap["cwd"] == cwd && !fresh && snap["slashCommandsPending"] != true {
			ts, err := time.Parse(time.RFC3339Nano, rawString(snap, "checkedAt"))
			if err == nil && time.Since(ts) < 5*time.Minute {
				return
			}
		}
	}
	path := s.providerScanDirectory(settings, cwd)
	skills, err := codex.WorkspaceSkills(ctx, s.UpstreamVersion, func(ctx context.Context) (*exec.Cmd, error) { return s.codexCommand(ctx, id) }, path)
	if err != nil {
		return
	}
	snap := object{"cwd": cwd, "checkedAt": now(), "skills": skills, "slashCommands": row["slashCommands"]}
	if row["status"] == "error" {
		snap["slashCommandsPending"] = true
	}
	snapshots = slices.DeleteFunc(slices.Clone(snapshots), func(v object) bool { return v["cwd"] == cwd })
	row = maps.Clone(row)
	row["workspaceSnapshots"] = append(snapshots, snap)
	rows[id] = row
}

func sameProviderStatuses(a, b []object) bool { return reflect.DeepEqual(a, b) }

func catalogDigest(row object) string {
	var groups [][]json.RawMessage
	for _, key := range []string{"slashCommands", "skills"} {
		list := []json.RawMessage{}
		fields := []string{"name", "description", "input"}
		if key == "skills" {
			fields = []string{"name", "path", "enabled", "description", "scope", "displayName", "shortDescription", "userInvocationOnly", "userInvocable"}
		}
		for _, entry := range providerRows(row[key]) {
			list = append(list, json.RawMessage(orderedIdentityJSON(entry, fields...)))
		}
		groups = append(groups, list)
	}
	sum := sha256.Sum256([]byte(jsJSON(groups)))
	return hex.EncodeToString(sum[:8])
}

func machineCatalogNames(row object) ([]object, []object) {
	commands, skills := []object{}, []object{}
	for _, cmd := range providerRows(row["slashCommands"]) {
		commands = append(commands, object{"name": cmd["name"]})
	}
	for _, skill := range providerRows(row["skills"]) {
		skill = maps.Clone(skill)
		delete(skill, "description")
		delete(skill, "shortDescription")
		skills = append(skills, skill)
	}
	return commands, skills
}

func providerReply(rows []object, input object, stream bool) []object {
	id, cwd := rawString(input, "instanceId"), rawString(input, "cwd")
	scoped := id != "" && cwd != ""
	if input["omitProviders"] == true && !scoped {
		return []object{}
	}
	if input["workspaceSnapshotsOnDemand"] != true {
		return rows
	}
	out := []object{}
	for _, row := range rows {
		if scoped && row["instanceId"] != id {
			continue
		}
		v := maps.Clone(row)
		delete(v, "workspaceSnapshots")
		catalog := input["providerCatalogsOnDemand"] == true && row["driver"] == "codex"
		if scoped {
			v["slashCommands"], v["skills"], v["models"] = []object{}, []object{}, []object{}
			if catalog && input["machineCatalog"] == true {
				v["slashCommands"], v["skills"] = machineCatalogNames(row)
				v["catalogDigest"] = catalogDigest(row)
			}
			snaps := []object{}
			for _, snap := range providerRows(row["workspaceSnapshots"]) {
				if snap["cwd"] == cwd {
					snaps = append(snaps, snap)
				}
			}
			if len(snaps) == 0 && catalog {
				snaps = append(snaps, object{"cwd": cwd, "checkedAt": row["checkedAt"], "slashCommands": row["slashCommands"], "skills": row["skills"], "slashCommandsPending": true})
			}
			v["workspaceSnapshots"] = snaps
		} else if stream && catalog {
			if input["providerCatalogDigests"] == true {
				v["slashCommands"], v["skills"], v["catalogDigest"] = []object{}, []object{}, catalogDigest(row)
			} else {
				v["slashCommands"], v["skills"] = machineCatalogNames(row)
			}
		}
		out = append(out, v)
	}
	return out
}

func (s *Server) refreshProviders(ctx context.Context, input object) (object, error) {
	if input["modelCatalogOnly"] == true {
		s.refreshManifest(ctx, 5*time.Minute, false)
		s.mu.Lock()
		current := s.providers.manifestDate == s.manifest.current.Load().UpdatedAt
		s.mu.Unlock()
		if current {
			return object{"providers": []object{}}, ctx.Err()
		}
		_, err := s.refreshProviderRegistry(ctx, nil, false)
		return object{"providers": []object{}}, err
	}
	if input["reloadSecrets"] == true && input["instanceId"] == nil {
		s.reloadSettingsSecrets(ctx)
	}
	if input["refreshModels"] == true {
		s.refreshManifest(ctx, 0, true)
	}
	rows, err := s.refreshProviderRegistry(ctx, input, true)
	if err != nil {
		return nil, err
	}
	return object{"providers": providerReply(rows, input, false)}, nil
}

func providerDeltas(previous, next []object) []object {
	before := map[string]object{}
	for _, row := range previous {
		before[rawString(row, "instanceId")] = row
	}
	out := make([]object, 0, len(next))
	for _, row := range next {
		copy := maps.Clone(row)
		if old := before[rawString(row, "instanceId")]; old != nil {
			for _, k := range []string{"models", "skills", "slashCommands"} {
				if reflect.DeepEqual(old[k], row[k]) {
					delete(copy, k)
				}
			}
		}
		out = append(out, copy)
	}
	return out
}
