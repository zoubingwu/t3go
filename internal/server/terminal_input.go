package server

import (
	"fmt"
	"math"
	"regexp"
	"slices"
)

type terminalKey struct{ thread, id string }
type terminalGrid struct{ cols, rows int }
type terminalInput struct {
	waitingFor *terminalProcess
	terminalKey
	terminalGrid
	cwd  string
	vars map[string]string
}

var terminalVarName = regexp.MustCompile("^[A-Za-z_][A-Za-z0-9_]*$")
var terminalProviderID = regexp.MustCompile("^[a-zA-Z][a-zA-Z0-9_-]*$")

func terminalNumber(p object, key string, required bool, minimum, maximum int) (int, error) {
	value, ok := p[key]
	if !ok {
		if required {
			return 0, fmt.Errorf("Missing key\n  at [%q]", key)
		}
		return 0, nil
	}
	if value == nil && !required && key != "expectedPid" {
		return 0, nil
	}
	n, ok := value.(float64)
	message := ""
	switch {
	case !ok:
		message = "Expected number"
		if !required && key != "expectedPid" {
			message += " | null"
		}
	case n != math.Trunc(n):
		message = "Expected an integer"
	case n < float64(minimum):
		message = fmt.Sprintf("Expected a value greater than or equal to %d", minimum)
		if key == "expectedPid" {
			message = "Expected a value greater than 0"
		}
	case maximum > 0 && n > float64(maximum):
		message = fmt.Sprintf("Expected a value less than or equal to %d", maximum)
	}
	if message != "" {
		return 0, fmt.Errorf("%s\n  at [%q]", message, key)
	}
	if n >= float64(math.MaxInt) {
		return math.MaxInt, nil
	}
	return int(n), nil
}
func parseTerminalInput(tag string, p object) (r terminalInput, e error) {
	if tag == "subscribeTerminalMetadata" {
		return r, nil
	}
	if r.thread, e = inputString(p, "threadId", true, true, 0); e != nil {
		return
	}
	if tag == "terminal.close" {
		r.id, e = optionalString(p, "terminalId", true, 128)
	} else {
		r.id, e = inputString(p, "terminalId", true, true, 128)
	}
	if e != nil {
		return
	}
	open, attach, resize := tag == "terminal.open", tag == "terminal.attach", tag == "terminal.resize"
	if open {
		r.cwd, e = inputString(p, "cwd", true, true, 0)
	} else if attach {
		r.cwd, e = optionalString(p, "cwd", true, 0)
	}
	if e != nil {
		return
	}
	if open || attach {
		if value := p["stopOnSettle"]; value != nil {
			if _, ok := value.(bool); !ok {
				return r, fmt.Errorf("Expected boolean | null\n  at [\"stopOnSettle\"]")
			}
		}
		if _, e = optionalString(p, "worktreePath", true, 0); e != nil {
			return
		}
	}
	if open || attach || resize {
		if r.cols, e = terminalNumber(p, "cols", resize, 1, 1000); e != nil {
			return
		}
		if r.rows, e = terminalNumber(p, "rows", resize, 1, 500); e != nil {
			return
		}
	}
	if open || attach {
		if raw := p["env"]; raw != nil {
			env, ok := raw.(object)
			if !ok {
				return r, fmt.Errorf("Expected object | null\n  at [\"env\"]")
			}
			r.vars = map[string]string{}
			for k, v := range env {
				if !terminalVarName.MatchString(k) || jsLength(k) > 128 {
					continue
				}
				value, ok := v.(string)
				if !ok {
					return r, fmt.Errorf("Expected string\n  at [\"env\"][%q]", k)
				}
				if jsLength(value) > 8192 {
					return r, fmt.Errorf("Expected a value with a length of at most 8192\n  at [\"env\"][%q]", k)
				}
				r.vars[k] = value
			}
			if len(r.vars) > 128 {
				return r, fmt.Errorf("Expected a value with at most 128 entries\n  at [\"env\"]")
			}
		}
		var provider string
		if provider, e = optionalString(p, "providerInstanceId", true, 64); e != nil {
			return
		}
		if provider != "" && !terminalProviderID.MatchString(provider) {
			return r, fmt.Errorf("Expected a string matching the RegExp ^[a-zA-Z][a-zA-Z0-9_-]*$\n  at [\"providerInstanceId\"]")
		}
	}
	if tag == "terminal.write" {
		data, err := inputString(p, "data", false, false, 65536)
		if err != nil {
			return r, err
		}
		for _, key := range []string{"bracketedPaste", "plainWrite"} {
			if v, ok := p[key]; ok {
				if !slices.Contains([]string{"start", "continue", "end", "abort"}, rawString(p, key)) || v == nil {
					return r, fmt.Errorf("Expected \"start\" | \"continue\" | \"end\" | \"abort\"\n  at [%q]", key)
				}
			}
		}
		if _, e = terminalNumber(p, "expectedPid", false, 1, 0); e != nil {
			return
		}
		if (p["plainWrite"] == "abort") != (data == "") {
			return r, fmt.Errorf("Expected <filter>")
		}
	}
	if attach {
		if _, e = terminalNumber(p, "maxHistoryBytes", false, 0, 0); e != nil {
			return
		}
	}
	var flags []string
	switch tag {
	case "terminal.open":
		flags = []string{"stopOnSettle"}
	case "terminal.attach":
		flags = []string{"supportsSnapshotSequenceState", "stopOnSettle", "restartIfNotRunning", "resume"}
	case "terminal.observe":
		flags = []string{"supportsSnapshotSequenceState"}
	case "terminal.close":
		flags = []string{"deleteHistory"}
	case "terminal.write":
		flags = []string{"binary", "reply"}
	}
	for _, key := range flags {
		v, ok := p[key]
		if !ok {
			continue
		}
		if _, ok := v.(bool); !ok {
			if tag == "terminal.write" {
				return r, fmt.Errorf("Expected boolean\n  at [%q]", key)
			}
			if v != nil {
				return r, fmt.Errorf("Expected boolean | null\n  at [%q]", key)
			}
		}
	}
	return
}
func (k terminalKey) failure(tag string) error {
	return &rpcFailure{object{"_tag": tag, "threadId": k.thread, "terminalId": k.id}}
}
