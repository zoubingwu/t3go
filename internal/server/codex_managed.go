package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

type codexInstallation struct {
	path, version string
}

func executableFile(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular() && fi.Size() > 0 && (runtime.GOOS == "windows" || fi.Mode().Perm()&0111 != 0)
}

func executableSuffix() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

func installRecord(path string) object {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 8193))
	var result object
	if err != nil || len(data) > 8192 || json.Unmarshal(data, &result) != nil {
		return nil
	}
	return result
}

func packagedCodex(base, v string) string {
	dir := filepath.Join(base, v)
	m := installRecord(filepath.Join(dir, "codex-package.json"))
	r := installRecord(filepath.Join(dir, ".install-complete.json"))
	target := str(r, "target")
	entry := "bin/codex" + executableSuffix()
	if r["version"] != v || target == "" || str(r, "sha256") == "" || m["target"] != target || m["version"] != v || m["layoutVersion"] != float64(1) || m["entrypoint"] != entry {
		return ""
	}
	for _, name := range []string{entry, "bin/codex-code-mode-host" + executableSuffix(), "codex-path/rg" + executableSuffix()} {
		if !executableFile(filepath.Join(dir, name)) {
			return ""
		}
	}
	return filepath.Join(dir, entry)
}

func (s *Server) managedInstallation(ctx context.Context) codexInstallation {
	base := s.codexInstallBase()
	if local := localCodexInstallation(ctx, s.codexVersionSupported); local.path != "" {
		return local
	}
	v := str(installRecord(filepath.Join(base, "active.json")), "version")
	if s.codexVersionSupported(v) {
		if bin := packagedCodex(base, v); bin != "" {
			return codexInstallation{bin, v}
		}
	}
	return codexInstallation{}
}

func localCodexInstallation(ctx context.Context, supported func(string) bool) codexInstallation {
	suffix := executableSuffix()
	bin, err := exec.LookPath("codex")
	if err != nil {
		return codexInstallation{}
	}
	path, err := filepath.EvalSymlinks(bin)
	if err != nil || !executableFile(path) {
		return codexInstallation{}
	}
	name := strings.ToLower(strings.TrimSuffix(filepath.Base(path), suffix))
	launcher := slices.Contains([]string{"volta-shim", "mise", "aqua-proxy"}, name)
	if runtime.GOOS == "windows" {
		launcher = launcher || !strings.EqualFold(filepath.Ext(path), ".exe") || executableFile(strings.TrimSuffix(path, ".exe")+".bunx") || executableFile(strings.TrimSuffix(path, ".exe")+".shim")
	} else if f, err := os.Open(path); err == nil {
		var prefix [2]byte
		_, err = io.ReadFull(f, prefix[:])
		f.Close()
		launcher = launcher || err == nil && string(prefix[:]) == "#!"
	}
	if !launcher && !executableFile(filepath.Join(filepath.Dir(path), "codex-code-mode-host"+suffix)) {
		return codexInstallation{}
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "--version").Output()
	version, ok := strings.CutPrefix(strings.TrimSpace(string(out)), "codex-cli ")
	if err != nil || !ok || !supported(version) || exec.CommandContext(ctx, bin, "app-server", "--help").Run() != nil {
		return codexInstallation{}
	}
	return codexInstallation{bin, version}
}

func (s *Server) managedCodexCommand(ctx context.Context, id string, instance object, arguments func([]string) []string) (*exec.Cmd, error) {
	i := &s.codexInstall
	i.Lock()
	installation := s.managedInstallation(ctx)
	if installation.path == "" {
		i.Unlock()
		return nil, errors.New("Set up managed Codex before starting a session.")
	}
	i.leases++
	i.Unlock()
	release := func() { i.Lock(); i.leases--; i.Unlock() }
	cmd, err := s.prepareManagedCodexCommand(ctx, id, instance, arguments, installation.path)
	if err != nil {
		release()
		return nil, err
	}
	context.AfterFunc(ctx, release)
	return cmd, nil
}

func (s *Server) prepareManagedCodexCommand(ctx context.Context, id string, instance object, arguments func([]string) []string, binary string) (*exec.Cmd, error) {
	endpoint, err := s.brokerEndpoint()
	if err != nil {
		return nil, err
	}
	controller, err := s.chatController(id, "runtime")
	if err != nil {
		return nil, err
	}
	r, err := controller.access(ctx, "")
	if err != nil {
		return nil, err
	}
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	shared, home, err := s.managedCodexHomes(id, asObject(instance["config"]))
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(home, 0700); err != nil {
		return nil, err
	}
	if shared != home {
		if err = linkManagedCodexSessions(shared, home); err != nil {
			return nil, err
		}
	}
	env := hostProviderEnvironment(map[string]string{})
	if err = setInstanceEnvironment(env, instance); err != nil {
		return nil, err
	}
	for _, key := range []string{"ACCESS_TOKEN", "T3CODE_CODEX_LAUNCH_ARGS", "OPENAI_API_KEY", "OPENAI_BASE_URL"} {
		delete(env, key)
	}
	env["CODEX_HOME"], env["CODEX_INTERNAL_ORIGINATOR_OVERRIDE"] = home, "T3 Code"
	helperArgs := []string{"__managed-chatgpt-token", endpoint, id, s.id, chatProfile(r)}
	provider := `model_providers.openai_token_sharing={name="OpenAI Token Sharing",base_url="https://api.openai.com/v1",model_catalog_url="https://api.openai.com/v1/models",wire_api="responses",requires_openai_auth=false,supports_websockets=false,auth={command=` + jsonValue(self) + `,args=` + jsonValue(helperArgs) + `,timeout_ms=80000,refresh_interval_ms=0}}`
	args := []string{"-c", `model_provider="openai_token_sharing"`, "-c", provider, "-c", "features.api_key_model_discovery=true", "-c", "features.multi_agent=false", "-c", "features.multi_agent_v2=false"}
	cmd := exec.CommandContext(ctx, binary, arguments(args)...)
	cmd.Dir, cmd.Env = s.Cwd, processEntries(env)
	return cmd, cmd.Err
}

func (s *Server) managedCodexHomes(id string, cfg object) (string, string, error) {
	shared := strings.TrimSpace(rawString(cfg, "homePath"))
	if shared == "" {
		shared = "~/.codex"
	}
	shared = absDir(expandHome(shared))
	shadow := strings.TrimSpace(rawString(cfg, "shadowHomePath"))
	if shadow == "" && id != "codex" {
		if !filepath.IsLocal(id) || filepath.Base(id) != id || id == "." {
			return "", "", errors.New("Invalid managed Codex instance ID.")
		}
		shadow = filepath.Join(s.dir, "providers", "codex", id, "shadow")
	}
	if shadow == "" {
		return shared, shared, nil
	}
	shadow = absDir(expandHome(shadow))
	if shared == shadow {
		return "", "", errors.New("The Codex shadow home must differ from the shared home.")
	}
	return shared, shadow, nil
}

func linkManagedCodexSessions(shared, home string) error {
	target := filepath.Join(shared, "sessions")
	link := filepath.Join(home, "sessions")
	if _, err := os.Lstat(link); !errors.Is(err, os.ErrNotExist) {
		// Earlier Go versions could create a real directory here. Keep it available for resume.
		return err
	}
	if err := os.MkdirAll(target, 0700); err != nil {
		return err
	}
	err := linkCodexSessionsDirectory(target, link)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	return err
}
