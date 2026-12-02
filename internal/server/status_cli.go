package server

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"golang.org/x/mod/semver"
)

type installedService struct {
	raw              []byte
	Supported        bool    `json:"supported"`
	Installed        bool    `json:"installed"`
	InstalledVersion *string `json:"installedVersion"`
	OtherBaseDir     *string `json:"otherBaseDir"`
}

type machineSetup struct {
	Service installedService `json:"service"`
	Connect struct {
		Enabled bool `json:"enabled"`
		Revoked bool `json:"revoked"`
	} `json:"connect"`
	LAN struct {
		Enabled          bool    `json:"enabled"`
		InheritedDefault bool    `json:"inheritedDefault"`
		HostOverride     *string `json:"hostOverride"`
	} `json:"lan"`
}

func validServiceVersion(v string) bool {
	version := "v" + v
	return semver.IsValid(version) && semver.Canonical(version)+semver.Build(version) == version
}

func readInstalledService(base, unit string) (installedService, error) {
	s := installedService{Supported: unit != ""}
	if !s.Supported {
		return s, nil
	}
	raw, err := os.ReadFile(unit)
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	s.Installed = true
	s.raw = raw
	target := serviceUnitHome(raw)
	if target != "" && realOrClean(absDir(target)) != realOrClean(base) {
		s.OtherBaseDir = &target
	}
	var state struct{ ActiveVersion string }
	raw, err = os.ReadFile(filepath.Join(base, "runtime", "service-state.json"))
	if err == nil && json.Unmarshal(raw, &state) == nil && validServiceVersion(state.ActiveVersion) {
		s.InstalledVersion = &state.ActiveVersion
	}
	return s, nil
}

// Service environment files use literal values, including quoted multiline strings.
var serviceEnvEntry = regexp.MustCompile("(?m)^[ \\t]*(?:export[ \\t]+)?([A-Za-z_][A-Za-z_0-9]*)[ \\t]*=[ \\t]*(?:'([^']*)'|\"([^\"]*)\"|`([^`]*)`|([^#\\r\\n]*))[^\\n]*")

func readServiceEnvironment(base string) ([]byte, map[string]string, error) {
	raw, err := os.ReadFile(filepath.Join(base, "service.env"))
	if err != nil && !os.IsNotExist(err) {
		return nil, nil, err
	}
	entries := map[string]string{}
	for _, m := range serviceEnvEntry.FindAllStringSubmatch(string(raw), -1) {
		entries[m[1]] = m[2] + strings.ReplaceAll(m[3], `\n`, "\n") + m[4] + strings.TrimSpace(m[5])
	}
	return raw, entries, nil
}

func readMachineSetup(base, dir, unit string) (machineSetup, error) {
	var setup machineSetup
	var err error
	setup.Service, err = readInstalledService(base, unit)
	if err != nil {
		return setup, err
	}
	_, entries, err := readServiceEnvironment(base)
	if err != nil {
		return setup, err
	}
	if host, ok := entries["T3CODE_HOST"]; ok {
		setup.LAN.HostOverride = &host
	}
	setup.LAN.Enabled = setup.Service.Installed && setup.Service.OtherBaseDir == nil
	if value, ok := entries["T3CODE_LAN"]; ok {
		lan, valid := doctorBool(value)
		if !valid {
			return setup, authCLIError("ConfigError", "SchemaError(Expected "+doctorBoolValues+"\n  at [\"T3CODE_LAN\"])")
		}
		setup.LAN.Enabled = lan
	} else {
		setup.LAN.InheritedDefault = setup.LAN.Enabled && setup.LAN.HostOverride == nil
	}

	secret := func(name string) string { return filepath.Join(dir, "secrets", name+".bin") }
	exists := func(name string) (bool, error) {
		_, err := os.Stat(secret(name))
		if os.IsNotExist(err) {
			return false, nil
		}
		return err == nil, err
	}
	setup.Connect.Revoked, err = exists("cloud-link-revoked")
	if err != nil || setup.Connect.Revoked {
		return setup, err
	}
	mode, err := os.ReadFile(secret("cloud-cli-desired-link"))
	switch {
	case err == nil:
		setup.Connect.Enabled = string(mode) != "publish_only"
	case os.IsNotExist(err):
		setup.Connect.Enabled, err = exists("cloud-endpoint-runtime-config")
	}
	return setup, err
}

var simpleShellWord = regexp.MustCompile(`^[\w@%+=:,./-]+$`)

func quoteServiceHome(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'"'"'`) + "'"
}

func statusHint(command string, cmd *cliArgs, extra ...string) string {
	args := []string{strings.TrimSpace("t3go " + command)}
	if dir := cmd.values["--base-dir"]; len(dir) > 0 {
		args = append(args, "--base-dir", dir[0])
	}
	args = append(args, extra...)
	for i, word := range args[1:] {
		if runtime.GOOS == "windows" {
			args[i+1] = `"` + strings.NewReplacer("`", "``", "$", "`$", `"`, `""`, "“", "““", "”", "””", "„", "„„").Replace(word) + `"`
		} else if !simpleShellWord.MatchString(word) {
			args[i+1] = quoteServiceHome(word)
		}
	}
	return strings.Join(args, " ")
}

func (s machineSetup) printRows(cmd *cliArgs, version string) {
	row := func(label, value string) { fmt.Printf("  %-15s%s\n", label, value) }
	if other := s.Service.OtherBaseDir; other != nil {
		row("Service", "installed for another T3 home · "+*other)
		fmt.Printf("\nPass `--base-dir %s` to manage it.\n", quoteServiceHome(*other))
		return
	}
	service := "not installed"
	if !s.Service.Supported {
		service = "unavailable"
	} else if s.Service.Installed {
		if s.Service.InstalledVersion != nil {
			version = *s.Service.InstalledVersion
		}
		service = "installed · t3@" + version
	}
	row("Service", service)
	connect := "off"
	if s.Connect.Enabled {
		connect = "on · your T3 account"
	} else if s.Connect.Revoked {
		connect = "off · link revoked. Run `" + statusHint("connect", cmd) + "`."
	}
	row("T3 Connect", connect)
	lan := "off"
	switch {
	case s.LAN.HostOverride != nil:
		lan = "overridden · T3CODE_HOST=" + *s.LAN.HostOverride
	case s.LAN.InheritedDefault:
		lan = "on · kept from an older install"
	case s.LAN.Enabled:
		lan = "on · pairing code only"
	}
	row("Local network", lan)
	if s.LAN.Enabled && s.LAN.HostOverride == nil {
		fmt.Println("\nAnyone on your LAN or tailnet can reach the port. A pairing code is the only lock.")
	}
	if s.LAN.InheritedDefault {
		fmt.Printf("Older installs keep LAN access on. Turn it off: `%s`.\n", statusHint("up", cmd, "--no-lan"))
	}
}

func StatusCLI(ctx context.Context, args []string, version string) error {
	cmd, err := parseCLIGroup(args, version, "t3go", releaseHelp, map[string]cliSubcommand{"status": {flags: []string{"--base-dir", "--json"}, boolean: []string{"--json"}}})
	if cmd == nil || err != nil {
		return err
	}
	opts, err := authOptions(cmd, releaseHelp, "")
	if err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	setup, err := readMachineSetup(filepath.Dir(opts.dir), opts.dir, serviceUnitPath(ctx, home))
	if err != nil {
		return err
	}
	if opts.json {
		out := json.NewEncoder(os.Stdout)
		out.SetIndent("", "  ")
		out.SetEscapeHTML(false)
		return out.Encode(setup)
	}
	fmt.Println("This machine")
	setup.printRows(cmd, version)
	if setup.Service.OtherBaseDir == nil {
		fmt.Printf("\nChange access: `%s`.\n", statusHint("up", cmd))
	}
	return nil
}
