package server

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
)

func cliHelpText(raw []byte) map[string]string {
	var help map[string]string
	if err := json.Unmarshal(raw, &help); err != nil {
		panic(err)
	}
	return help
}

var cliBooleans = strings.Fields("true yes on 1 y false no off 0 n")

var cliLogLevels = strings.Fields("all trace debug info warn warning error fatal none")

type cliArgs struct {
	sub, target, level string
	second             string
	values             map[string][]string
}

type cliSubcommand struct {
	argument          string
	secondArgument    string
	optionalArgument  bool
	requiredFlags     []string
	flags             []string
	boolean, repeated []string
	expected          map[string]string
}

func parseCLIGroup(args []string, version, group string, helpText map[string]string, commands map[string]cliSubcommand) (*cliArgs, error) {
	var sub string
	var unknown bool
	groups := map[string]bool{"": true}
	for key := range helpText {
		if i := strings.LastIndexByte(key, ' '); i >= 0 {
			groups[key[:i]] = true
		}
	}
	flags, help, showVersion := true, false, false
	var positional, problems []string
	values := map[string][]string{}
	for i := 0; i < len(args); i++ {
		word := args[i]
		if flags && word == "--" {
			flags = false
			continue
		}
		if !flags || !strings.HasPrefix(word, "-") || word == "-" && commands[sub].secondArgument == "message" {
			if flags && groups[sub] && !unknown {
				child := word
				if sub != "" {
					child = sub + " " + word
				}
				if _, ok := helpText[child]; ok && word != "" && !strings.Contains(word, " ") {
					sub = child
				} else {
					unknown = true
					problems = append(problems, fmt.Sprintf("Unknown subcommand %s for %s", jsJSON(word), jsJSON(strings.TrimSpace(group+" "+sub))))
				}
			} else {
				positional = append(positional, word)
			}
			continue
		}
		name, value, assigned := strings.Cut(word, "=")
		switch name {
		case "--help", "-h":
			help = true
			continue
		case "--version", "-v":
			showVersion = true
			continue
		}
		if bare, negated := strings.CutPrefix(name, "--no-"); negated && slices.Contains(commands[sub].boolean, "--"+bare) && !assigned {
			name = "--" + bare
			assigned = true
			value = "false"
		}
		if name != "--log-level" && !slices.Contains(commands[sub].flags, name) {
			problems = append(problems, "Unrecognized flag: "+name+" in command "+strings.TrimSpace(group+" "+sub))
			continue
		}
		if slices.Contains(commands[sub].boolean, name) && !assigned {
			value = "true"
			assigned = true
			if i+1 < len(args) && slices.Contains(cliBooleans, args[i+1]) {
				i++
				value = args[i]
			}
		}
		if !assigned {
			if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") && !(commands[sub].expected[name] == "integer" && traceDecimal.MatchString(args[i+1])) {
				expected := "string"
				if hint := commands[sub].expected[name]; hint != "" {
					expected = hint
				}
				if name == "--log-level" {
					expected = strings.Join(cliLogLevels, " | ")
				}
				problems = append(problems, "Missing value for flag "+name+". Expected: "+expected)
				continue
			}
			i++
			value = args[i]
		}
		values[name] = append(values[name], value)
	}
	if help {
		fmt.Print(helpText[sub])
		return nil, nil
	}
	if showVersion {
		fmt.Println("t3go v" + version)
		return nil, nil
	}
	for _, name := range append(slices.Clone(commands[sub].flags), "--log-level") {
		if n := len(values[name]); n > 1 && !slices.Contains(commands[sub].repeated, name) {
			problems = append(problems, fmt.Sprintf("Invalid value for flag %s: \"%d occurrences\". Expected: at most 1 value", name, n))
		}
	}
	level := "info"
	if v := values["--log-level"]; len(v) == 1 {
		level = v[0]
		if !slices.Contains(cliLogLevels, level) {
			problems = append(problems, "Invalid value for flag --log-level: "+jsJSON(level)+`. Expected: "all" | "trace" | "debug" | "info" | "warn" | "warning" | "error" | "fatal" | "none"`)
		}
	}
	count := 0
	if commands[sub].argument != "" {
		count = 1
	}
	if commands[sub].secondArgument != "" {
		count++
	}
	if !unknown && len(positional) > count {
		extra := positional[count:]
		words := make([]string, len(extra))
		for i, a := range extra {
			words[i] = jsJSON(a)
		}
		label := "Unexpected positional argument: "
		if len(extra) > 1 {
			label = "Unexpected positional arguments: "
		}
		problems = append(problems, label+strings.Join(words, ", "))
	} else if len(problems) == 0 && len(positional) < count && !commands[sub].optionalArgument {
		fields := []string{commands[sub].argument, commands[sub].secondArgument}
		problems = append(problems, "Missing required argument: "+fields[len(positional)])
	}
	if len(problems) == 0 {
		for _, name := range commands[sub].requiredFlags {
			if len(values[name]) == 0 {
				problems = append(problems, "Missing required flag: "+name)
				break
			}
		}
	}
	if len(problems) > 0 {
		header := "ERROR"
		if len(problems) > 1 {
			header = "ERRORS"
		}
		fmt.Print(helpText[sub])
		fmt.Fprintf(os.Stderr, "\n%s\n  %s\n", header, strings.Join(problems, "\n  "))
		return nil, ErrCLIReported
	}
	if sub == "" {
		fmt.Print(helpText[""])
		return nil, nil
	}
	parsed := &cliArgs{sub: sub, level: level, values: values}
	if len(positional) > 0 {
		parsed.target = positional[0]
	}
	if len(positional) > 1 {
		parsed.second = positional[1]
	}
	return parsed, nil
}
