package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func (s *Server) antigravityHome(instance string) string {
	key := sha256.Sum256([]byte(instance))
	return filepath.Join(s.dir, "providers", "antigravity", hex.EncodeToString(key[:]))
}

func antigravityAuth(cfg object) string {
	return cmp.Or(rawString(cfg, "authMethod"), "oauth-personal")
}

func antigravityAuthIssue(cfg object) error {
	project := rawString(cfg, "gcpProject") != "" && rawString(cfg, "gcpLocation") != ""
	key := strings.TrimSpace(rawString(cfg, "apiKey")) != ""
	switch antigravityAuth(cfg) {
	case "oauth-personal":
	case "oauth-business":
		if !project {
			return errors.New("Gemini Enterprise needs a GCP project and location in the Antigravity provider settings.")
		}
	case "agent-platform":
		if !project && !key {
			return errors.New("Agent Platform needs an API key, or a GCP project and location, in the Antigravity provider settings.")
		}
	case "gemini-api-key":
		if !key {
			return errors.New("Enter a Gemini API key in the Antigravity provider settings.")
		}
	default:
		return errors.New("Unknown Antigravity sign-in method.")
	}
	return nil
}

func (s *Server) antigravityCommand(ctx context.Context, instance string, entry object, cwd string) (*exec.Cmd, error) {
	cfg := asObject(entry["config"])
	if err := antigravityAuthIssue(cfg); err != nil {
		return nil, err
	}
	home := s.antigravityHome(instance)
	cmd, err := s.nativeProviderCommand(ctx, entry, cwd, "agy", "acp", "--gemini-dir", home, "--app-data-dir", "antigravity-acp")
	if err != nil {
		return nil, err
	}
	method := antigravityAuth(cfg)
	profile := object{"auth": object{"type": method}}
	gcp := object{}
	if id := rawString(cfg, "gcpProject"); id != "" {
		gcp["project"] = id
	}
	if location := rawString(cfg, "gcpLocation"); location != "" {
		gcp["location"] = location
	}
	if len(gcp) > 0 {
		profile["gcp"] = gcp
	}
	dir := filepath.Join(home, "antigravity-acp")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	data, err := json.Marshal(profile)
	if err != nil {
		return nil, err
	}
	if err := writeConfigFileAtomically(filepath.Join(dir, "settings.json"), data); err != nil {
		return nil, err
	}
	env := map[string]string{}
	for _, kv := range cmd.Env {
		k, v, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(k) {
		case "GEMINI_API_KEY", "GOOGLE_API_KEY", "GOOGLE_APPLICATION_CREDENTIALS", "GOOGLE_CLOUD_PROJECT", "GOOGLE_CLOUD_LOCATION", "GOOGLE_CLOUD_QUOTA_PROJECT", "GOOGLE_GENAI_USE_VERTEXAI", "GCLOUD_PROJECT", "CLOUDSDK_CORE_PROJECT", "AGY_ACP_CCPA_PROJECT", "AGY_ACP_ENABLE_OAUTH", "BROWSER":
		default:
			env[k] = v
		}
	}
	env["GEMINI_HOME"], env["AGY_ACP_FORCE_FILE_STORAGE"], env["AGY_CLI_DISABLE_AUTO_UPDATE"] = home, "1", "true"
	env["PYTHONUNBUFFERED"] = "1"
	switch method {
	case "oauth-personal":
		env["SSH_CONNECTION"] = cmp.Or(env["SSH_CONNECTION"], "127.0.0.1 0 127.0.0.1 0")
	case "gemini-api-key":
		env["GEMINI_API_KEY"] = rawString(cfg, "apiKey")
	case "agent-platform":
		if key := rawString(cfg, "apiKey"); key != "" {
			env["GOOGLE_API_KEY"] = key
		}
	}
	cmd.Env = processEntries(env)
	return cmd, nil
}

func (s *Server) probeAntigravity(ctx context.Context, instance string, entry, row object) {
	row["status"] = "error"
	if _, err := s.nativeProviderCommand(ctx, entry, s.Cwd, "agy"); err != nil {
		row["message"] = "Antigravity ACP runtime is not installed. Set the agy executable path in provider settings."
		return
	}
	row["installed"] = true
	cfg := asObject(entry["config"])
	if err := antigravityAuthIssue(cfg); err != nil {
		row["message"] = err.Error()
		return
	}
	method := antigravityAuth(cfg)
	home := s.antigravityHome(instance)
	var snapshot struct {
		Method string
		Models []object
	}
	if data, err := os.ReadFile(filepath.Join(home, "t3go-models.json")); err == nil {
		_ = json.Unmarshal(data, &snapshot)
	}
	if strings.HasPrefix(method, "oauth-") && snapshot.Method != method {
		if _, err := os.Stat(filepath.Join(home, "antigravity-acp", "acp_token.json")); err != nil {
			row["status"] = "warning"
			row["auth"] = object{"status": "unauthenticated", "type": method}
			row["message"] = "Sign in to Antigravity in Settings before you continue."
			return
		}
	}
	row["auth"] = object{"status": "authenticated", "type": method}
	row["status"] = "ready"
	row["models"] = acpSessionModels(nil, "antigravity-default", "Default")
	if snapshot.Method == method && len(snapshot.Models) > 0 {
		row["models"] = snapshot.Models
	}
}

func (s *Server) rememberAntigravityModels(instance, method string, setup object) {
	models := acpSessionModels(setup, "antigravity-default", "Default")
	if data, err := json.Marshal(object{"method": method, "models": models}); err == nil {
		_ = writeConfigFileAtomically(filepath.Join(s.antigravityHome(instance), "t3go-models.json"), data)
	}
}

func (a *acpOptions) antigravityMode(mode string) error {
	choice := "default"
	opt := a.option("mode")
	choices, key := opt["options"], "value"
	modes := asObject(a.setup["modes"])
	if opt == nil {
		choices, key = modes["availableModes"], "id"
	}
	if mode == "auto" && acpOffers(choices, key, "auto") {
		choice = "auto"
	}
	if opt != nil {
		return a.set("mode", choice, false)
	}
	if modes == nil || modes["currentModeId"] == choice {
		return nil
	}
	_, err := a.cli.Call("session/set_mode", object{"sessionId": a.session, "modeId": choice})
	return err
}

// The agy launcher unpacks its runtime before serving ACP. Reclaim its files after exit.
func antigravityTemp(cmd *exec.Cmd) (func(), error) {
	dir, err := os.MkdirTemp("", "t3go-agy-")
	if err != nil {
		return nil, err
	}
	cmd.Env = append(cmd.Env, "TMPDIR="+dir, "TEMP="+dir, "TMP="+dir)
	return func() { _ = os.RemoveAll(dir) }, nil
}
