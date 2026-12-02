package server

import (
	_ "embed"
	"fmt"
	"slices"
	"strings"
)

//go:embed cli_help.json
var releaseHelpJSON []byte

var releaseHelp = cliHelpText(releaseHelpJSON)

func cliGroupHelp(group string) map[string]string {
	help := map[string]string{"": releaseHelp[group]}
	for path, text := range releaseHelp {
		if action, ok := strings.CutPrefix(path, group+" "); ok {
			help[action] = text
		}
	}
	return help
}

// StartupCLIInfo runs informational actions before reading server configuration.
func StartupCLIInfo(args []string, version string) (bool, error) {
	if len(args) == 0 {
		return false, nil
	}
	information := args[0] == "help"
	for _, word := range args {
		if word == "--" {
			break
		}
		name, _, _ := strings.Cut(word, "=")
		if slices.Contains([]string{"--help", "-h", "--version", "-v", "--no-help", "--no-version"}, name) {
			information = true
			break
		}
	}
	if !information {
		return false, nil
	}
	root := cliSubcommand{
		argument: "cwd", optionalArgument: true,
		flags:    strings.Fields("--mode --port --host --base-dir --dev-url --no-browser --bootstrap-fd --auto-bootstrap-project-from-cwd --log-websocket-events --log-ws-events --tailscale-serve --tailscale-serve-port --lan"),
		boolean:  strings.Fields("--no-browser --auto-bootstrap-project-from-cwd --log-websocket-events --log-ws-events --tailscale-serve --lan"),
		expected: map[string]string{"--port": "integer", "--bootstrap-fd": "integer", "--tailscale-serve-port": "integer", "--mode": "web | desktop"},
	}
	parsed, err := parseCLIGroup(args, version, "t3go", releaseHelp, map[string]cliSubcommand{"": root, "help": {}, "serve": root})
	if err == nil && parsed != nil && parsed.sub == "help" {
		fmt.Print(releaseHelp[""])
	}
	return true, err
}
