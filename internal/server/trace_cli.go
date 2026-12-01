package server

import (
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

//go:embed trace_help.json
var traceHelpJSON []byte
var traceHelp = cliHelpText(traceHelpJSON)

func traceArgumentError(name, value, reason string) error {
	fmt.Print(traceHelp["summary"])
	if value == "" {
		return policyUserError("Missing value for flag " + name + ". " + reason)
	}
	return policyUserError("Invalid value for flag " + name + ": " + jsJSON(value) + ". " + reason)
}

func traceInteger(value string) (int, string) {
	n, ok := traceFinite(value)
	if !ok {
		return 0, "Expected a string representing a finite number"
	}
	if !safeInteger(n) {
		return 0, "Expected an integer"
	}
	return int(n), ""
}

func traceConfigInt(name string, fallback int) (int, error) {
	value := os.Getenv(name)
	if value == "" {
		return fallback, nil
	}
	n, reason := traceInteger(value)
	if reason != "" {
		fmt.Printf("[%s] ERROR (#2): ConfigError: SchemaError(%s\n  at [%q])\n", time.Now().Format("15:04:05.000"), reason, name)
		return 0, ErrCLIReported
	}
	return n, nil
}

func TraceCLI(args []string, version string) error {
	cmd, err := parseCLIGroup(args, version, "t3go trace", traceHelp, map[string]cliSubcommand{
		"summary": {flags: []string{"--base-dir", "--since", "--limit"}, expected: map[string]string{"--limit": "integer"}},
	})
	if err != nil || cmd == nil {
		return err
	}
	var window *traceWindow
	if v := cmd.values["--since"]; len(v) > 0 {
		var ok bool
		window, ok = traceSince(v[0], time.Now())
		if !ok {
			return traceArgumentError("--since", v[0], "Expected: Schema validation failed: Invalid duration. Use values like 5m, 1h, 30d, or 15 minutes.")
		}
	}
	limit := 25
	if v := cmd.values["--limit"]; len(v) > 0 {
		n, reason := traceInteger(v[0])
		if reason != "" {
			return traceArgumentError("--limit", v[0], reason)
		}
		if n < 1 {
			return traceArgumentError("--limit", v[0], "Expected: Schema validation failed: Expected a value greater than or equal to 1")
		}
		limit = n
	}
	backups, err := traceConfigInt("T3CODE_TRACE_MAX_FILES", 10)
	if err != nil {
		return err
	}
	file := os.Getenv("T3CODE_TRACE_FILE")
	if file == "" {
		base := os.Getenv("T3CODE_HOME")
		if v := cmd.values["--base-dir"]; len(v) > 0 {
			base = v[0]
		}
		base = strings.Trim(base, jsWhitespace)
		if base == "" {
			base = "~/.t3"
		}
		file = filepath.Join(absDir(expandHome(base)), "userdata", "logs", "server.trace.ndjson")
	}
	if err := traceSummary(os.Stdout, file, window, limit, backups); err != nil {
		fmt.Printf("[%s] ERROR (#2): TraceFileReadError: %s\n", time.Now().Format("15:04:05.000"), err)
		return ErrCLIReported
	}
	return nil
}
