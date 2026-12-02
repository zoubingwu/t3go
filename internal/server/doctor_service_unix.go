//go:build !windows

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"
)

var linuxServiceHome = regexp.MustCompile("(?m)^Environment=T3CODE_HOME=(.*)$")
var launchdHome = regexp.MustCompile(`<key>T3CODE_HOME</key>\s*<string>([^<]*)</string>`)

func systemdUnitFolder(ctx context.Context, home string) string {
	config := os.Getenv("XDG_CONFIG_HOME")
	if !filepath.IsAbs(config) {
		config = filepath.Join(home, ".config")
	}
	probe, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	b, err := exec.CommandContext(probe, "busctl", "--user", "--json=short", "get-property", "org.freedesktop.systemd1", "/org/freedesktop/systemd1", "org.freedesktop.systemd1.Manager", "UnitPath").Output()
	var doc struct{ Data []string }
	if err == nil && json.Unmarshal(b, &doc) == nil {
		for _, p := range doc.Data {
			dir, ok := strings.CutSuffix(p, ".control")
			if ok && filepath.IsAbs(p) && strings.HasSuffix(dir, "/systemd/user") && slices.Contains(doc.Data, dir) {
				return dir
			}
		}
	}
	return filepath.Join(config, "systemd", "user")
}
func serviceUnitPath(ctx context.Context, home string) string {
	switch runtime.GOOS {
	case "linux":
		return filepath.Join(systemdUnitFolder(ctx, home), "t3code.service")
	case "darwin":
		return filepath.Join(home, "Library", "LaunchAgents", "com.t3tools.t3code.service.plist")
	}
	return ""
}

func serviceUnitHome(raw []byte) string {
	var target string
	if m := linuxServiceHome.FindSubmatch(raw); m != nil {
		target = strings.TrimSpace(string(m[1]))
		if len(target) >= 2 && target[0] == '"' && target[len(target)-1] == '"' {
			target = strings.NewReplacer(`\"`, `"`, `\\`, `\`).Replace(target[1 : len(target)-1])
		}
		target = strings.ReplaceAll(target, "%%", "%")
	} else if m := launchdHome.FindSubmatch(raw); m != nil {
		target = strings.NewReplacer("&lt;", "<", "&gt;", ">", "&amp;", "&").Replace(string(m[1]))
	}
	return target
}

func withDoctorServiceStopped(ctx context.Context, base string, operation func() error) (err error) {
	home, e := os.UserHomeDir()
	if e != nil {
		return e
	}
	unit := serviceUnitPath(ctx, home)
	var tool string
	var enabled, active, stop, restart, reset []string
	var stopLabel string
	switch runtime.GOOS {
	case "linux":
		tool = "systemctl"
		stopLabel = "stopping the installed service"
		enabled = []string{"--user", "is-enabled", "t3code.service"}
		active = []string{"--user", "is-active", "t3code.service"}
		stop = []string{"--user", "stop", "t3code.service"}
		reset = []string{"--user", "reset-failed", "t3code.service"}
		restart = []string{"--user", "restart", "t3code.service"}
	case "darwin":
		const label = "com.t3tools.t3code.service"
		domain := fmt.Sprintf("gui/%d", os.Getuid())
		job := domain + "/" + label
		tool = "launchctl"
		stopLabel = "stopping the installed launch agent"
		active = []string{"print", job}
		stop = []string{"bootout", "--wait", job}
		restart = []string{"bootstrap", domain, unit}
	default:
		return operation()
	}
	raw, e := os.ReadFile(unit)
	if e != nil {
		return operation()
	}
	target := serviceUnitHome(raw)
	if target == "" {
		return operation()
	}
	if realOrClean(absDir(target)) != realOrClean(absDir(base)) {
		return operation()
	}
	run := func(parent context.Context, args []string, label string, timeout time.Duration) error {
		cmdCtx, cancel := context.WithTimeout(parent, timeout)
		defer cancel()
		err := exec.CommandContext(cmdCtx, tool, args...).Run()
		if err == nil {
			return nil
		}
		msg := "Background setup failed while " + label
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() >= 0 {
			msg += fmt.Sprintf(" (exit code %d)", exit.ExitCode())
		}
		return &doctorError{"BootServiceCommandError", msg + "."}
	}
	isEnabled := enabled != nil && run(ctx, enabled, "", 5*time.Second) == nil
	isActive := run(ctx, active, "", 5*time.Second) == nil
	restore := isEnabled || isActive
	if restore {
		defer func() {
			release := context.WithoutCancel(ctx)
			if reset != nil {
				_ = run(release, reset, "clearing the service's failed state", 10*time.Second)
			}
			startErr := run(release, restart, "restarting the service after a failed update", 30*time.Second)
			if err == nil {
				err = startErr
			}
		}()
	}
	if err = run(ctx, stop, stopLabel, 120*time.Second); err != nil && restore {
		return err
	}
	return operation()
}
