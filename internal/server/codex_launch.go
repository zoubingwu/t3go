package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"

	"t3go/internal/codex"
)

func (s *Server) openCodex(ctx context.Context, id string) (*codex.Client, error) {
	release, err := s.maintenance.enter(ctx, id, 1)
	if err != nil {
		return nil, err
	}
	defer release()
	cmd, err := s.codexCommand(ctx, id)
	if err != nil {
		return nil, err
	}
	isolateWorktreeProcess(cmd)
	return codex.Open(cmd, s.UpstreamVersion, func(version string) error {
		advisory := s.manifest.current.Load().advisory("codex", version, s.UpstreamVersion)
		if advisory["status"] != "broken" {
			return nil
		}
		recommendation := "a newer version"
		for _, key := range []string{"recommendedVersion", "recommendedRange"} {
			if value, ok := advisory[key].(string); ok {
				recommendation = value
				break
			}
		}
		return fmt.Errorf("Codex %s does not work with this T3 Code release. Update Codex to %s, then retry.", version, recommendation)
	})
}

func (s *Server) codexCommand(ctx context.Context, id string) (*exec.Cmd, error) {
	return s.codexProcess(ctx, id, codexAppServerArgs)
}

func codexAppServerArgs(args []string) []string {
	return append([]string{"app-server", "-c", "thread_unload_delay_secs=0"}, args...)
}

func (s *Server) codexProcess(ctx context.Context, id string, arguments func([]string) []string) (*exec.Cmd, error) {
	settings, err := s.runtimeSettings()
	if err != nil {
		return nil, err
	}
	return s.configuredCodexProcess(ctx, settings, id, arguments)
}

func (s *Server) configuredCodexProcess(ctx context.Context, settings object, id string, arguments func([]string) []string) (*exec.Cmd, error) {
	instance := asObject(asObject(settings["providerInstances"])[id])
	config := asObject(instance["config"])
	if provider := configuredProvider(settings, id); provider.driver != "codex" || !provider.enabled {
		return nil, fmt.Errorf("no Codex adapter for %s", id)
	}
	if config["setupMode"] == "managed" {
		return s.managedCodexCommand(ctx, id, instance, arguments)
	}
	if strings.TrimSpace(rawString(config, "shadowHomePath")) != "" {
		return nil, errors.New("Codex shadow home is unavailable")
	}
	env := hostProviderEnvironment(map[string]string{"CODEX_INTERNAL_ORIGINATOR_OVERRIDE": "T3 Code"})
	if err := setInstanceEnvironment(env, instance); err != nil {
		return nil, err
	}
	if home := rawString(config, "homePath"); strings.TrimSpace(home) != "" {
		env["CODEX_HOME"] = absDir(expandHome(home))
	}
	binary := expandHome(rawString(config, "binaryPath"))
	if binary == "" {
		binary = "codex"
	}
	if runtime.GOOS != "windows" {
		path, ok := terminalShellPath(binary, s.Cwd, env["PATH"])
		if !ok {
			return nil, &exec.Error{Name: binary, Err: exec.ErrNotFound}
		}
		binary = path
	}
	line := rawString(config, "launchArgs")
	if override := env["T3CODE_CODEX_LAUNCH_ARGS"]; strings.Trim(override, jsWhitespace) != "" {
		line = override
	}
	args := arguments(providerArgs(line))
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Dir, cmd.Env = s.Cwd, processEntries(env)
	return cmd, cmd.Err
}

func hostProviderEnvironment(env map[string]string) map[string]string {

	for _, entry := range os.Environ() {
		key, value, _ := strings.Cut(entry, "=")
		if runtime.GOOS == "windows" {
			key = strings.ToUpper(key)
		}
		env[key] = value
	}
	stripTerminalAppImage(env)
	return env
}

func setInstanceEnvironment(env map[string]string, instance object) error {
	vars := map[string]string{}
	for _, entry := range arrayField(instance, "environment") {
		v := asObject(entry)
		value, ok := v["value"].(string)
		if !ok || v["secret"] != nil {
			return fmt.Errorf("Could not read %s from its secret provider. Unlock it, then refresh.", rawString(v, "name"))
		}
		name := rawString(v, "name")
		if runtime.GOOS == "windows" {
			name = strings.ToUpper(name)
		}
		vars[name] = value
	}
	applyProviderVariables(env, vars)
	return nil
}
