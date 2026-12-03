package server

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"golang.org/x/mod/semver"
)

var providerShellWord = regexp.MustCompile(`^[\w./:@=-]+$`)

type providerInstall struct {
	lockKey, executable, displayName string
	args                             []string
	env                              []string
	packageName                      string
	latest                           func(context.Context) string
}

func (s *Server) providerInstallation(settings object, id string) *providerInstall {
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
	if strings.HasPrefix(real, "/nix/store/") {
		return nil
	}
	if !ok {
		return nativeProviderInstall(selected.driver, path, real)
	}
	if strings.Contains(prefix+"/", "/node_modules/") {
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
	install := &providerInstall{
		lockKey: "npm-global:" + prefix, executable: npm, displayName: "npm",
		args:        []string{"install", "-g", "--prefix", prefix, "--allow-scripts=" + pkg, pkg + "@latest"},
		packageName: pkg, env: processEntries(env),
	}
	install.latest = func(ctx context.Context) string { return install.npmLatest(ctx, prefix, pkg) }
	return install
}

func (i *providerInstall) updateArgs(version string) []string {
	if version == "" {
		return i.args
	}
	args := slices.Clone(i.args)
	args[len(args)-1] = i.packageName + "@" + version
	return args
}

func (i *providerInstall) command(ctx context.Context, args []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, i.executable, args...)
	cmd.Env = i.env
	return cmd
}

func (i *providerInstall) probe(ctx context.Context, args ...string) object {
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

func (i *providerInstall) npmLatest(ctx context.Context, prefix, pkg string) string {
	data := i.probe(ctx, "outdated", "-g", "--prefix", prefix, "--json", pkg)
	if data == nil || data["error"] != nil {
		return ""
	}
	if version := rawString(asObject(data[pkg]), "latest"); version != "" {
		return version
	}
	data = i.probe(ctx, "ls", "-g", "--prefix", prefix, "--depth", "0", "--json", pkg)
	return rawString(asObject(asObject(data["dependencies"])[pkg]), "version")
}

func (i *providerInstall) advisory(row object, latest string) object {
	advisory := unknownVersion(row)
	advisory["canUpdate"], advisory["canInstallVersion"] = true, i.packageName != ""
	words := append([]string{i.displayName}, i.args...)
	for index, word := range words {
		if !providerShellWord.MatchString(word) {
			words[index] = "'" + strings.ReplaceAll(word, "'", "'\\''") + "'"
		}
	}
	advisory["updateCommand"] = strings.Join(words, " ")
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
