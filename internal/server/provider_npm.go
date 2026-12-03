package server

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"golang.org/x/mod/semver"
)

// The resolved provider executable identifies the npm prefix that owns the install.
type npmProviderInstall struct {
	prefix, pkg, npm string
	env              []string
}

func (s *Server) npmProvider(settings object, id string) *npmProviderInstall {
	selected := configuredProvider(settings, id)
	if !selected.enabled || !s.policy.driverAllowed(selected.driver) || runtime.GOOS == "windows" {
		return nil
	}
	var binary, pkg string
	switch selected.driver {
	case "codex":
		binary, pkg = "codex", "@openai/codex"
	case "claudeAgent":
		binary, pkg = "claude", "@anthropic-ai/claude-code"
	default:
		return nil
	}
	instance := asObject(asObject(settings["providerInstances"])[id])
	cfg := asObject(instance["config"])
	if cfg["setupMode"] == "managed" {
		return nil
	}
	if path := rawString(cfg, "binaryPath"); path != "" {
		binary = expandHome(path)
	}
	env := hostProviderEnvironment(map[string]string{})
	if err := setInstanceEnvironment(env, instance); err != nil {
		return nil
	}
	path, ok := terminalShellPath(binary, s.Cwd, env["PATH"])
	if !ok {
		return nil
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil
	}
	prefix, _, ok := strings.Cut(real, "/lib/node_modules/"+pkg+"/")
	if !ok || strings.Contains(prefix+"/", "/node_modules/") || strings.HasPrefix(real, "/nix/store/") {
		return nil
	}
	if _, install, mise := strings.Cut(prefix, "/mise/installs/"); mise && !strings.HasPrefix(install, "node/") {
		return nil
	}
	if prefix == "" {
		prefix = "/"
	}
	npm, ok := terminalShellPath("npm", s.Cwd, env["PATH"])
	if !ok {
		return nil
	}
	return &npmProviderInstall{prefix, pkg, npm, processEntries(env)}
}

func (i *npmProviderInstall) args(version string) []string {
	return []string{"install", "-g", "--prefix", i.prefix, "--allow-scripts=" + i.pkg, i.pkg + "@" + version}
}

func (i *npmProviderInstall) command(ctx context.Context, args []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, i.npm, args...)
	cmd.Env = i.env
	return cmd
}

func (i *npmProviderInstall) probe(ctx context.Context, args ...string) object {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	cmd := i.command(ctx, args)
	out := cappedOutput{limit: 256 << 10}
	cmd.Stdout = &out
	var status *exec.ExitError
	if err := cmd.Run(); err != nil && !(errors.As(err, &status) && status.ExitCode() == 1) {
		return nil
	}
	var data object
	if out.truncated || json.Unmarshal(out.b.Bytes(), &data) != nil {
		return nil
	}
	return data
}

func (i *npmProviderInstall) latest(ctx context.Context) string {
	data := i.probe(ctx, "outdated", "-g", "--prefix", i.prefix, "--json", i.pkg)
	if data == nil || data["error"] != nil {
		return ""
	}
	if version := rawString(asObject(data[i.pkg]), "latest"); version != "" {
		return version
	}
	data = i.probe(ctx, "ls", "-g", "--prefix", i.prefix, "--depth", "0", "--json", i.pkg)
	return rawString(asObject(asObject(data["dependencies"])[i.pkg]), "version")
}

func (i *npmProviderInstall) advisory(row object, latest string) object {
	advisory := unknownVersion(row)
	advisory["canUpdate"], advisory["canInstallVersion"] = true, true
	args := i.args("latest")
	if !simpleShellWord.MatchString(i.prefix) {
		args[3] = quoteServiceHome(i.prefix)
	}
	advisory["updateCommand"] = "npm " + strings.Join(args, " ")
	if latest == "" {
		return advisory
	}
	advisory["latestVersion"] = latest
	current := rawString(row, "version")
	if current != "" {
		advisory["status"] = "current"
		if semver.Compare("v"+strings.TrimPrefix(current, "v"), "v"+strings.TrimPrefix(latest, "v")) < 0 {
			advisory["status"], advisory["message"] = "behind_latest", "Install the update now or review provider settings."
		}
	}
	return advisory
}
