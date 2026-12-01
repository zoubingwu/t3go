package server

import (
	"fmt"
	"regexp"
	"runtime"
	"strings"
	"unicode/utf8"
)

var plainCommandArgument = regexp.MustCompile(`^[A-Za-z0-9_@+:,./-]+$`)
var quotePosixArgument = strings.NewReplacer("'", `'\''`, `\`, `'\\'`)
var commandControls = regexp.MustCompile(`[\x00-\x1f\x7f-\x{9f}\x{2028}\x{2029}]`)

// Render subprocess arguments for Effect-compatible diagnostics. Execution always uses argv.
func displayCommand(program string, args []string) string {
	words := []string{program}
	for _, arg := range args {
		if runtime.GOOS == "windows" {
			arg = displayWindowsArg(arg)
		} else if !plainCommandArgument.MatchString(arg) {
			arg = "'" + quotePosixArgument.Replace(arg) + "'"
		}
		words = append(words, commandControls.ReplaceAllStringFunc(arg, func(s string) string {
			switch s {
			case "\n":
				return `\n`
			case "\t":
				return `\t`
			case "\r":
				return `\r`
			}
			r, _ := utf8.DecodeRuneInString(s)
			return fmt.Sprintf(`\u%04x`, r)
		}))
	}
	return strings.Join(words, " ")
}

func displayWindowsArg(arg string) string {
	if arg != "" && !strings.ContainsAny(arg, " \t\n\v\"") {
		return arg
	}
	var b strings.Builder
	b.WriteByte('"')
	slashes := 0
	for _, r := range arg {
		if r == '\\' {
			slashes++
			continue
		}
		if r == '"' {
			slashes = slashes*2 + 1
		}
		b.WriteString(strings.Repeat("\\", slashes))
		b.WriteRune(r)
		slashes = 0
	}
	b.WriteString(strings.Repeat("\\", slashes*2))
	b.WriteByte('"')
	return b.String()
}
