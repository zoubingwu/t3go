package server

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/term"
)

func UpCLI(ctx context.Context, args []string, version string) error {
	toggles := []string{"--lan", "--yes"}
	cmd, err := parseCLIGroup(args, version, "t3go", releaseHelp, map[string]cliSubcommand{"up": {flags: append([]string{"--base-dir"}, toggles...), boolean: toggles}})
	if err != nil || cmd == nil {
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
	return setupServiceAccess(ctx, cmd, version, home, opts.dir, serviceUnitPath(ctx, home))
}

func accessTerminal(cmd *cliArgs) bool {
	return !cmd.enabled("--yes") && term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
}

func chooseLAN(cmd *cliArgs, setup machineSetup) (enabled, proceed bool, err error) {
	if len(cmd.values["--lan"]) > 0 {
		return cmd.enabled("--lan"), true, nil
	}
	enabled = setup.LAN.Enabled || !setup.Service.Installed
	if cmd.enabled("--yes") {
		return enabled, true, nil
	}
	if !accessTerminal(cmd) {
		if setup.Service.Installed {
			return enabled, true, nil
		}
		return false, false, policyUserError("No terminal. Choose --lan or --no-lan, or pass --yes for LAN access.")
	}
	prompt := "[y/N]"
	if enabled {
		prompt = "[Y/n]"
	}
	fmt.Printf("Allow LAN and tailnet connections with a pairing code? %s ", prompt)
	answer, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil {
		return false, false, err
	}
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "":
		return enabled, true, nil
	case "y", "yes":
		return true, true, nil
	case "n", "no":
		return false, true, nil
	default:
		return false, false, nil
	}
}

func confirmAccessChange(update bool) bool {
	message := "Apply changes and restart? Running agent turns will stop."
	if update {
		message = "Update and restart T3 Code? Running agent turns will stop."
	}
	fmt.Printf("%s [Y/n] ", message)
	answer, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "", "y", "yes":
		return true
	}
	return false
}

func printAccessNext(cmd *cliArgs, lan, installed bool) {
	if lan {
		fmt.Printf("Run `%s`. Use the code on your other device.\n", statusHint("pair", cmd))
	} else {
		if installed {
			fmt.Println("Remote access is off. T3 Code still runs here in the background.")
		} else {
			fmt.Printf("Remote access is off. Run `%s` to use T3 Code here.\n", statusHint("", cmd))
		}
	}
}

func writeServiceLAN(base string, value *string) error {
	raw, _, err := readServiceEnvironment(base)
	if err != nil {
		return err
	}
	contents := string(raw)
	var out strings.Builder
	start := 0
	written := false
	for _, m := range serviceEnvEntry.FindAllStringSubmatchIndex(contents, -1) {
		if contents[m[2]:m[3]] != "T3CODE_LAN" {
			continue
		}
		out.WriteString(contents[start:m[0]])
		if !written && value != nil {
			fmt.Fprintf(&out, "T3CODE_LAN=%s\n", *value)
			written = true
		}
		start = m[1]
		if start < len(contents) && contents[start] == '\n' {
			start++
		}
	}
	out.WriteString(contents[start:])
	text := strings.TrimRight(out.String(), "\n")
	if text != "" {
		text += "\n"
	}
	if !written && value != nil {
		text += "T3CODE_LAN=" + *value + "\n"
	}
	if text == contents {
		return nil
	}
	return writeConfigFileAtomically(filepath.Join(base, "service.env"), []byte(text))
}

func setServiceLAN(base string, lan bool) error {
	v := strconv.FormatBool(lan)
	return writeServiceLAN(base, &v)
}
