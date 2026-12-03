package server

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type fxBackend struct{ id, name string }

func fxBackends(env []string) []fxBackend {
	list := []fxBackend{{"gateway", "Vercel AI Gateway"}, {"codex", "Codex subscription"}, {"grok", "Grok subscription"}}
	dir := acpEnv(env, "FX_HOME")
	if dir == "" {
		home := acpEnv(env, "HOME")
		if home == "" {
			return list
		}
		dir = filepath.Join(home, ".fx")
	}
	var profile struct{ Providers map[string]json.RawMessage }
	data, err := os.ReadFile(filepath.Join(dir, "settings.json"))
	if err != nil || json.Unmarshal(data, &profile) != nil {
		return list
	}
	for _, id := range slices.Sorted(maps.Keys(profile.Providers)) {
		if id != "" && !slices.ContainsFunc(list, func(b fxBackend) bool { return b.id == id }) {
			list = append(list, fxBackend{id, id})
		}
	}
	return list
}

func (s *Server) probeFx(ctx context.Context, entry, row object) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	version, err := s.nativeProviderCommand(ctx, entry, s.Cwd, "fx", "--version")
	row["status"] = "error"
	if err != nil {
		row["message"] = "fx is not installed or not on PATH."
		return
	}
	data, err := version.Output()
	if err != nil {
		row["message"] = "Failed to run fx --version."
		return
	}
	row["installed"] = true
	for _, word := range strings.Fields(string(data)) {
		word = strings.TrimPrefix(word, "v")
		if _, ok := policyVersion(word); ok {
			row["version"] = word
			break
		}
	}
	read := func(backend, arg string, out any) bool {
		cmd, err := s.nativeProviderCommand(ctx, entry, s.Cwd, "fx", arg, "--json")
		if err != nil {
			return false
		}
		if backend != "" {
			cmd.Env = append(cmd.Env, "FX_PROVIDER="+backend, "FX_MODEL=default")
		}
		raw, err := cmd.Output()
		return err == nil && json.Unmarshal(raw, out) == nil
	}
	type status struct {
		Auth, Model string
		AuthHelp    string `json:"auth_help"`
	}
	var current status
	read("", "status", &current)
	base := maps.Clone(providerRows(providerCatalog["fx"]["models"])[0])
	if current.Model != "" {
		base["name"] = "Default (" + current.Model + ")"
	}
	models := []object{base}
	var subs []object
	auth := current.Auth
	for _, b := range fxBackends(version.Env) {
		var state status
		read(b.id, "status", &state)
		sub := object{"name": b.name}
		if state.Auth == "missing" {
			sub["unavailableReason"] = cmp.Or(state.AuthHelp, "Sign in to "+b.name+" on this machine.")
		}
		subs = append(subs, sub)
		if state.Auth == "missing" {
			continue
		}
		if state.Auth != "" && (auth == "" || auth == "missing") {
			auth = b.name
		}
		var list struct{ IDs []string }
		read(b.id, "models", &list)
		seen := map[string]bool{}
		for _, id := range list.IDs {
			id = strings.TrimSpace(id)
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			models = append(models, object{"slug": b.id + ":" + id, "name": id, "subProvider": b.name, "isCustom": false, "capabilities": base["capabilities"]})
		}
	}
	row["models"], row["subProviders"] = models, subs
	switch auth {
	case "missing":
		row["auth"], row["message"] = object{"status": "unauthenticated"}, "Run `fx login` to sign in."
	case "":
		row["status"], row["message"] = "warning", "fx is installed but login state could not be determined."
	default:
		row["status"], row["auth"] = "ready", object{"status": "authenticated", "label": auth}
		delete(row, "message")
	}
}
