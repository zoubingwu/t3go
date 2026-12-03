package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"time"
)

func (s *Server) kiroCommand(ctx context.Context, entry object, cwd string, args ...string) (*exec.Cmd, error) {
	return s.nativeProviderCommand(ctx, entry, cwd, "kiro-cli", args...)
}

func (s *Server) nativeProviderCommand(ctx context.Context, entry object, cwd, fallback string, args ...string) (*exec.Cmd, error) {
	env := hostProviderEnvironment(map[string]string{})
	if err := setInstanceEnvironment(env, entry); err != nil {
		return nil, err
	}
	delete(env, "T3CODE_THREAD_MCP_TOKEN")
	binary := expandHome(cmp.Or(rawString(asObject(entry["config"]), "binaryPath"), fallback))
	if runtime.GOOS != "windows" {
		path, ok := terminalShellPath(binary, s.Cwd, env["PATH"])
		if !ok {
			return nil, &exec.Error{Name: binary, Err: exec.ErrNotFound}
		}
		binary = path
	}
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Dir, cmd.Env = cwd, processEntries(env)
	isolateWorktreeProcess(cmd)
	return cmd, cmd.Err
}

func (s *Server) probeKiro(ctx context.Context, entry, row object) {
	run := func(args ...string) ([]byte, error) {
		probe, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		cmd, err := s.kiroCommand(probe, entry, s.Cwd, args...)
		if err != nil {
			return nil, err
		}
		return cmd.Output()
	}
	version, err := run("--version")
	row["status"] = "error"
	if errors.Is(err, exec.ErrNotFound) {
		row["message"] = "Kiro CLI (`kiro-cli`) is not installed or not on PATH."
		return
	}
	row["installed"] = true
	if err != nil {
		row["message"] = "Failed to run `kiro-cli --version`."
		return
	}
	for _, s := range strings.Fields(string(version)) {
		if _, ok := policyVersion(s); ok {
			row["version"] = s
			break
		}
	}
	who, err := run("whoami", "--format", "json")
	if err != nil {
		if bytes.Contains(who, []byte(`"account":null`)) {
			row["auth"] = object{"status": "unauthenticated"}
			row["message"] = "Kiro CLI is installed but not signed in. Run `kiro-cli login`."
			return
		}
		row["status"], row["message"] = "warning", "Could not confirm the Kiro sign-in. Run `kiro-cli whoami` to check."
		return
	}
	var account object
	line, _, _ := bytes.Cut(bytes.TrimSpace(who), []byte("\n"))
	_ = json.Unmarshal(line, &account)
	auth := object{"status": "authenticated", "label": "Kiro account"}
	if account["accountType"] == "ApiKey" {
		auth["type"], auth["label"] = "api_key", "Kiro API key"
	} else if email := rawString(account, "email"); email != "" {
		auth["email"] = email
	}
	row["auth"], row["status"] = auth, "ready"
	delete(row, "message")
	data, err := run("chat", "--list-models", "--format", "json")
	var list struct {
		Default string `json:"default_model"`
		Models  []struct {
			ID   string `json:"model_id"`
			Name string `json:"model_name"`
		}
	}
	if err != nil || json.Unmarshal(data, &list) != nil || len(list.Models) == 0 {
		return
	}
	def := cmp.Or(list.Default, "auto")
	caps := object{"optionDescriptors": []any{}}
	defaultModel := object{"slug": "default", "name": "Kiro default", "isDefault": true, "isCustom": false, "aliases": []string{def}, "capabilities": caps}
	models := make([]object, 0, len(list.Models)+1)
	for _, m := range list.Models {
		if m.ID == "" {
			continue
		}
		name := cmp.Or(m.Name, m.ID)
		if m.ID == def {
			defaultModel["name"] = name
			models = append(models, defaultModel)
		} else {
			models = append(models, object{"slug": m.ID, "name": name, "isCustom": false, "capabilities": caps})
		}
	}
	if !slices.ContainsFunc(models, func(m object) bool { return m["slug"] == "default" }) {
		models = append([]object{defaultModel}, models...)
	}
	row["models"] = configuredCatalogModels(models, arrayField(asObject(entry["config"]), "customModels"))
}
