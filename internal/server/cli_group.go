package server

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"unicode/utf16"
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
	hasTarget          bool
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

func cliSuggestions(input string, candidates []string, flag bool) string {
	if flag {
		input = strings.TrimLeft(input, "-")
	}
	word := utf16.Encode([]rune(input))
	best := 2
	var matches []string
	for _, name := range candidates {
		candidate := name
		if flag {
			candidate = strings.TrimLeft(name, "-")
		}
		if len(word) > len(candidate)+best || len(candidate) > len(word)+best {
			continue
		}
		row := make([]int, len(candidate)+1)
		for i := range row {
			row[i] = i
		}
		for i, ch := range word {
			previous := row[0]
			row[0] = i + 1
			for j := range len(candidate) {
				diagonal := previous
				if ch != uint16(candidate[j]) {
					diagonal++
				}
				previous, row[j+1] = row[j+1], min(diagonal, row[j]+1, row[j+1]+1)
			}
		}
		distance := row[len(candidate)]
		if distance < best {
			best, matches = distance, nil
		}
		if distance == best {
			matches = append(matches, name)
		}
	}
	if len(matches) == 0 {
		return ""
	}
	return "\n\n  Did you mean this?\n    " + strings.Join(matches, "\n    ")
}

func cliCommandSuggestions(input, help string) string {
	_, entries, _ := strings.Cut(help, "\nSUBCOMMANDS\n")
	var names []string
	for line := range strings.Lines(entries) {
		if !strings.HasPrefix(line, "  ") {
			break
		}
		if fields := strings.Fields(line); len(fields) != 0 {
			names = append(names, fields[0])
		}
	}
	return cliSuggestions(input, names, false)
}

func (c cliSubcommand) flagSuggestions(input string) string {
	var names []string
	for _, name := range c.flags {
		names = append(names, name)
		if slices.Contains(c.boolean, name) {
			names = append(names, "--no-"+strings.TrimPrefix(name, "--"))
		}
	}
	return cliSuggestions(input, names, true)
}

func reportCLIProblems(help string, problems []string) error {
	header := "ERROR"
	if len(problems) > 1 {
		header = "ERRORS"
	}
	fmt.Print(help)
	fmt.Fprintf(os.Stderr, "\n%s\n  %s\n", header, strings.Join(problems, "\n  "))
	return ErrCLIReported
}

func repeatedCLIFlag(name string, n int) string {
	return fmt.Sprintf("Invalid value for flag %s: \"%d occurrences\". Expected: at most 1 value", name, n)
}

func invalidCLIBoolean(name, value string) string {
	return "Invalid value for flag " + name + ": " + jsJSON(value) + ". Expected \"" + strings.Join(cliBooleans, "\" | \"") + "\""
}

func (c *cliArgs) enabled(name string) bool {
	return slices.Contains(cliBooleans[:5], c.first(name))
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
	flags := true
	invalidGlobalSyntax := false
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
					problems = append(problems, fmt.Sprintf(`Unknown subcommand "%s" for "%s"`, word, strings.TrimSpace(group+" "+sub))+cliCommandSuggestions(word, helpText[sub]))
				}
			} else {
				positional = append(positional, word)
			}
			continue
		}
		name, value, assigned := strings.Cut(word, "=")
		switch name {
		case "-h":
			name = "--help"
		case "-v":
			name = "--version"
		}
		if bare, negated := strings.CutPrefix(name, "--no-"); negated {
			positive := "--" + bare
			global := positive == "--help" || positive == "--version"
			if global || slices.Contains(commands[sub].boolean, positive) {
				if !assigned && i+1 < len(args) && slices.Contains(cliBooleans, args[i+1]) {
					i++
					value, assigned = args[i], true
				}
				if assigned {
					problems = append(problems, "Invalid value for flag "+positive+": "+jsJSON(value)+". Expected: omit the value and use "+word+" by itself to set "+positive+" to false")
					invalidGlobalSyntax = invalidGlobalSyntax || global
					continue
				}
				name, value, assigned = positive, "false", true
			}
		}
		globalSwitch := name == "--help" || name == "--version"
		if !globalSwitch && name != "--log-level" && !slices.Contains(commands[sub].flags, name) {
			problems = append(problems, "Unrecognized flag: "+name+" in command "+strings.TrimSpace(group+" "+sub)+commands[sub].flagSuggestions(name))
			continue
		}
		if (globalSwitch || slices.Contains(commands[sub].boolean, name)) && !assigned {
			value = "true"
			assigned = true
			if i+1 < len(args) && slices.Contains(cliBooleans, args[i+1]) {
				i++
				value = args[i]
			}
		}
		if !assigned {
			if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") && !(args[i+1] == "-" && name == "--from") && !(commands[sub].expected[name] == "integer" && traceDecimal.MatchString(args[i+1])) {
				expected := "string"
				if hint := commands[sub].expected[name]; hint != "" {
					expected = hint
				}
				if name == "--log-level" {
					expected = strings.Join(cliLogLevels, " | ")
					invalidGlobalSyntax = true
				}
				problems = append(problems, "Missing value for flag "+name+". Expected: "+expected)
				continue
			}
			i++
			value = args[i]
		}
		values[name] = append(values[name], value)
	}
	if !invalidGlobalSyntax && !unknown {
		for _, name := range []string{"--help", "--version"} {
			v := values[name]
			if len(v) == 0 {
				continue
			}
			if len(v) > 1 {
				return nil, reportCLIProblems(helpText[sub], []string{repeatedCLIFlag(name, len(v))})
			}
			if !slices.Contains(cliBooleans, v[0]) {
				return nil, reportCLIProblems(helpText[sub], []string{invalidCLIBoolean(name, v[0])})
			}
			if name == "--help" {
				fmt.Print(helpText[sub])
			} else {
				fmt.Println("t3go v" + version)
			}
			return nil, nil
		}
	}
	if len(problems) > 0 {
		return nil, reportCLIProblems(helpText[sub], problems)
	}
	for _, name := range commands[sub].flags {
		v := values[name]
		if len(v) > 1 && !slices.Contains(commands[sub].repeated, name) {
			return nil, reportCLIProblems(helpText[sub], []string{repeatedCLIFlag(name, len(v))})
		}
		if len(v) == 1 && slices.Contains(commands[sub].boolean, name) && !slices.Contains(cliBooleans, v[0]) {
			return nil, reportCLIProblems(helpText[sub], []string{invalidCLIBoolean(name, v[0])})
		}
	}
	count := 0
	if commands[sub].argument != "" {
		count = 1
	}
	if commands[sub].secondArgument != "" {
		count++
	}
	if len(positional) > count {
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
	} else if len(positional) < count && !commands[sub].optionalArgument {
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
		return nil, reportCLIProblems(helpText[sub], problems)
	}
	level := "info"
	if v := values["--log-level"]; len(v) > 0 {
		if len(v) > 1 {
			return nil, reportCLIProblems(helpText[sub], []string{repeatedCLIFlag("--log-level", len(v))})
		}
		level = v[0]
		if !slices.Contains(cliLogLevels, level) {
			message := "Invalid value for flag --log-level: " + jsJSON(level) + `. Expected: "all" | "trace" | "debug" | "info" | "warn" | "warning" | "error" | "fatal" | "none"`
			return nil, reportCLIProblems(helpText[sub], []string{message})
		}
	}
	if sub == "" {
		fmt.Print(helpText[""])
		return nil, nil
	}
	parsed := &cliArgs{sub: sub, level: level, values: values}
	if len(positional) > 0 {
		parsed.target = positional[0]
		parsed.hasTarget = true
	}
	if len(positional) > 1 {
		parsed.second = positional[1]
	}
	return parsed, nil
}
