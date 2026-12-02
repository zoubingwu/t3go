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

type accessRoutes struct{ connect, lan bool }

func UpCLI(ctx context.Context, args []string, version string) error {
	toggles := []string{"--connect", "--lan", "--yes", "--headless"}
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

func chooseAccess(cmd *cliArgs, setup machineSetup, version string) (accessRoutes, bool, error) {
	routes := accessRoutes{setup.Connect.Enabled, setup.LAN.Enabled}
	setConnect, setLAN := len(cmd.values["--connect"]) > 0, len(cmd.values["--lan"]) > 0
	if setConnect || setLAN {
		if setConnect {
			routes.connect = cmd.enabled("--connect")
		}
		if setLAN {
			routes.lan = cmd.enabled("--lan")
		}
		return routes, true, nil
	}
	if !setup.Service.Installed {
		routes.connect = true
	}
	if accessTerminal(cmd) {
		if setup.Service.Installed {
			fmt.Println("Current setup")
			setup.printRows(cmd, version)
			fmt.Println()
		}
		return selectAccessRoutes(routes)
	}
	if !cmd.enabled("--yes") && !setup.Service.Installed {
		return routes, false, policyUserError("No terminal. Choose access with --connect or --lan, or use --yes for the default. See `t3go up --help`.")
	}
	return routes, true, nil
}

// Arrow keys select a route, space toggles it, and enter confirms both choices.
func selectAccessRoutes(routes accessRoutes) (accessRoutes, bool, error) {
	fd := int(os.Stdin.Fd())
	previous, err := term.MakeRaw(fd)
	if err != nil {
		return routes, false, err
	}
	defer term.Restore(fd, previous)
	reader := bufio.NewReader(os.Stdin)
	cursor := 0
	fmt.Print("Allow connections through:\r\n")
	for {
		for i, v := range []struct {
			title string
			on    bool
		}{{"T3 Connect", routes.connect}, {"Local network", routes.lan}} {
			pointer, mark := " ", " "
			if cursor == i {
				pointer = ">"
			}
			if v.on {
				mark = "x"
			}
			fmt.Printf("\r\x1b[2K%s [%s] %s\r\n", pointer, mark, v.title)
		}
		key, err := reader.ReadByte()
		if err != nil {
			return routes, false, err
		}
		switch key {
		case 3, 4:
			return routes, false, nil
		case '\r', '\n':
			return routes, true, nil
		case ' ':
			if cursor == 0 {
				routes.connect = !routes.connect
			} else {
				routes.lan = !routes.lan
			}
		case 27:
			if ch, _ := reader.ReadByte(); ch == '[' {
				if ch, _ = reader.ReadByte(); ch == 'A' || ch == 'B' {
					cursor = 1 - cursor
				}
			}
		case 'a':
			routes = accessRoutes{true, true}
		case 'i':
			routes = accessRoutes{!routes.connect, !routes.lan}
		case 'n':
			routes = accessRoutes{}
		}
		fmt.Print("\x1b[2A")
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

func (r accessRoutes) printNext(cmd *cliArgs, installed bool) {
	if r.connect {
		fmt.Println("On your other device, sign in to T3 Connect with the same account.")
	}
	if r.lan {
		fmt.Printf("Run `%s`. Use the code on your other device.\n", statusHint("pair", cmd))
	}
	if !r.lan && !r.connect {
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
