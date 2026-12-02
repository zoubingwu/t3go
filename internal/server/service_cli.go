package server

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"golang.org/x/mod/semver"
)

//go:embed service_units/*.unit
var serviceUnits embed.FS

var plistPath = regexp.MustCompile("(<key>PATH</key>\n\\s*<string>)[^<]*(</string>)")
var systemdQuote = regexp.MustCompile(`[\s"'\\]`)
var systemdUnsafe = regexp.MustCompile(`[\x00-\x1f\x7f"'\\]`)
var unitInstallBin = regexp.MustCompile(`(?m)^Environment=T3CODE_INSTALL_BIN_DIR=(.*)$|<key>T3CODE_INSTALL_BIN_DIR</key>\s*<string>([^<]*)</string>`)
var xmlServiceText = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
var xmlServiceUnescape = strings.NewReplacer("&lt;", "<", "&gt;", ">", "&amp;", "&")

func renderServiceUnit(raw, home, base, entry, log, searchPath string) string {
	template, _ := serviceUnits.ReadFile("service_units/" + runtime.GOOS + ".unit")
	unit := string(template)
	bin := os.Getenv("T3CODE_INSTALL_BIN_DIR")
	if bin == "" {
		if m := unitInstallBin.FindStringSubmatch(raw); m != nil {
			bin = xmlServiceUnescape.Replace(m[2])
			if m[1] != "" {
				bin = strings.ReplaceAll(strings.NewReplacer(`\"`, `"`, `\\`, `\`).Replace(strings.Trim(m[1], `"`)), "%%", "%")
			}
		}
	}
	if bin == "" {
		unit = strings.ReplaceAll(unit, "Environment=T3CODE_INSTALL_BIN_DIR=@BIN@\n", "")
		unit = strings.ReplaceAll(unit, "    <key>T3CODE_INSTALL_BIN_DIR</key>\n    <string>@BIN@</string>\n", "")
	}
	if runtime.GOOS == "linux" {
		quote := func(s string) string {
			s = strings.ReplaceAll(s, "%", "%%")
			if systemdQuote.MatchString(s) {
				return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
			}
			return s
		}
		return strings.NewReplacer("@ENTRY@", quote(entry), "@BASE@", quote(base), "@BIN@", quote(bin), "@LOG@", strings.ReplaceAll(log, "%", "%%")).Replace(unit)
	}
	argument := func(s string) string {
		if runtime.GOOS == "windows" {
			s += s[len(strings.TrimRight(s, `\`)):]
		}
		return xmlServiceText.Replace(s)
	}
	return strings.NewReplacer(
		"@ENTRY@", argument(entry), "@BASE@", argument(base), "@LOG@", argument(log),
		"@BIN@", xmlServiceText.Replace(bin), "@HOME@", xmlServiceText.Replace(home), "@PATH@", xmlServiceText.Replace(searchPath),
		"@USER@", xmlServiceText.Replace(os.Getenv("USERDOMAIN")+`\`+os.Getenv("USERNAME")),
		"@CONHOST@", xmlServiceText.Replace(filepath.Join(serviceSystemRoot(), "System32", "conhost.exe")),
	).Replace(unit)
}

func serviceSystemRoot() string {
	for _, key := range []string{"SystemRoot", "windir"} {
		if v := os.Getenv(key); v != "" {
			return v
		}
	}
	return `C:\Windows`
}

func serviceFileText(path string) string {
	b, _ := os.ReadFile(path)
	return strings.TrimSpace(string(b))
}

func (s installedService) current(home, base, log, version string) bool {
	runtimeDir := filepath.Join(base, "runtime", "versions", version)
	if s.InstalledVersion == nil || *s.InstalledVersion != version || serviceFileText(filepath.Join(runtimeDir, ".install-complete")) != version {
		return false
	}
	var state struct {
		Protocol int
		Update   *struct{ Status string }
	}
	if json.Unmarshal([]byte(serviceFileText(filepath.Join(base, "runtime", "service-state.json"))), &state) != nil || (state.Protocol != 3 && state.Protocol != 4) || (state.Update != nil && state.Update.Status == "pending") {
		return false
	}
	unit := decodeServiceUnit(s.raw)
	if installed := serviceUnitHome(s.raw); installed != "" && installed != base {
		unit = strings.ReplaceAll(unit, installed, base)
	}
	if runtime.GOOS == "darwin" {
		unit = plistPath.ReplaceAllString(unit, "${1}${2}")
	}
	for _, name := range []string{"t3go", "t3"} {
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		entry := filepath.Join(runtimeDir, name)
		if _, err := os.Stat(entry); err != nil || runtime.GOOS == "linux" && systemdUnsafe.MatchString(entry) {
			continue
		}
		if unit == renderServiceUnit(unit, home, base, entry, log, "") {
			return true
		}
	}
	return false
}

func serviceProbe(ctx context.Context, name string, args ...string) (string, bool) {
	probe, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(probe, name, args...)
	cmd.WaitDelay = 200 * time.Millisecond
	raw, err := cmd.Output()
	return strings.TrimSpace(string(raw)), err == nil
}

func serviceProblemText(problem, install, restart string) string {
	switch problem {
	case "user-manager-unavailable":
		return "Cannot reach the systemd user manager. Run `systemctl --user status` in a login session for the service user. Install your distribution's systemd user-session support if it is missing; do not run T3 with sudo."
	case "linger-unavailable":
		return "Cannot check whether this user can run services after logout. Run `loginctl show-user \"$(id -un)\" --property=Linger` and check that systemd-logind is available."
	case "linger-disabled":
		return "Lingering is disabled. T3 Code will stop when your last login session ends and will not start at boot. Run `sudo loginctl enable-linger \"$(id -un)\"` on this machine, then retry the service command as your normal user."
	case "service-disabled":
		return "The service is not enabled to start automatically. Run `" + install + "` to repair it."
	case "service-stopped":
		return "The service is not running. Check the service log (on Linux, also `systemctl --user status t3code.service`), then run `" + install + "`."
	case "restart-pending":
		return "A newer version is installed but the service is still running the previous one. Run `" + restart + "` to switch."
	}
	return ""
}

func ServiceCLI(ctx context.Context, args []string, version string) error {
	help := cliGroupHelp("service")
	cmd, err := parseCLIGroup(args, version, "t3go service", help, map[string]cliSubcommand{
		"status":    {flags: []string{"--base-dir"}},
		"install":   {flags: []string{"--base-dir", "--allow-downgrade"}, boolean: []string{"--allow-downgrade"}},
		"update":    {flags: []string{"--base-dir", "--allow-downgrade"}, boolean: []string{"--allow-downgrade"}},
		"restart":   {flags: []string{"--base-dir"}},
		"uninstall": {flags: []string{"--base-dir"}},
	})
	if err != nil || cmd == nil {
		return err
	}
	if cmd.sub == "protect" {
		return fmt.Errorf("service %s is unavailable", cmd.sub)
	}
	opts, err := authOptions(cmd, help, "")
	if err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	base := filepath.Dir(opts.dir)
	unit := serviceUnitPath(ctx, home)
	if cmd.sub != "status" {
		return manageBootService(ctx, cmd, version, home, opts.dir, unit)
	}
	service, err := readInstalledService(base, unit)
	if err != nil {
		return err
	}
	install := statusHint("service install", cmd)
	fmt.Println("T3 Code service")
	switch {
	case !service.Supported:
		fmt.Println("  Status: unavailable on this machine\n  Supported on: Linux with systemd, macOS with launchd, Windows with Task Scheduler")
	case !service.Installed:
		fmt.Printf("  Status: not installed\n  Next: Run `%s`.\n", install)
	case service.OtherBaseDir != nil:
		fmt.Printf("  Status: installed for another T3 home\n  Base dir: %s\n  Next: Pass `--base-dir %s` to manage it.\n", *service.OtherBaseDir, quoteServiceHome(*service.OtherBaseDir))
	default:
		problems := serviceProblems(ctx, base)
		if _, err := os.Stat(filepath.Join(base, "runtime", ".restart-pending")); err == nil {
			problems = append(problems, "restart-pending")
		}
		log := filepath.Join(opts.dir, "logs", "boot-service.log")
		newer := service.InstalledVersion != nil && semver.Compare("v"+*service.InstalledVersion, "v"+version) > 0
		current := len(problems) == 0 && service.current(home, base, log, version)
		switch {
		case current:
			fmt.Printf("  Status: installed · t3@%s\n", version)
		case newer:
			fmt.Printf("  Status: installed · t3@%s (newer than this t3@%s CLI)\n", *service.InstalledVersion, version)
		default:
			fmt.Println("  Status: needs an update or repair")
		}
		fmt.Printf("  Unit: %s\n  Logs: %s\n", unit, log)
		if runtime.GOOS == "linux" {
			printServiceProtection(ctx, filepath.Dir(unit))
		}
		for _, problem := range problems {
			fmt.Printf("  [%s] %s\n", problem, serviceProblemText(problem, install, statusHint("service restart", cmd)))
		}
		if newer {
			fmt.Printf("  Next: Run `%s` to match it, or pass `--allow-downgrade` to `%s` explicitly.\n", statusHint("update", cmd, *service.InstalledVersion), install)
		} else if !current {
			fmt.Printf("  Next: Run `%s` to repair it.\n", install)
		}
	}
	return nil
}
