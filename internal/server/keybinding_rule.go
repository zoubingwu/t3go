package server

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

const maxKeybindings = 256

type keyRule struct {
	Key     string `json:"key"`
	Command string `json:"command"`
	When    string `json:"when,omitempty"`
}

type keyShortcut struct {
	Key   string `json:"key"`
	Meta  bool   `json:"metaKey"`
	Ctrl  bool   `json:"ctrlKey"`
	Shift bool   `json:"shiftKey"`
	Alt   bool   `json:"altKey"`
	Mod   bool   `json:"modKey"`
}

func parseShortcut(key string) (keyShortcut, bool) {
	var s keyShortcut
	parts := strings.Split(cases.Lower(language.Und).String(key), "+")
	for i := range parts {
		parts[i] = strings.Trim(parts[i], jsWhitespace)
	}
	n := len(parts)
	for n > 0 && parts[n-1] == "" {
		n--
	}
	switch len(parts) - n {
	case 0:
	case 2:
		parts = append(parts[:n], "+")
	default:
		return s, false
	}
	for _, p := range parts {
		switch p {
		case "cmd", "meta":
			s.Meta = true
		case "ctrl", "control":
			s.Ctrl = true
		case "shift":
			s.Shift = true
		case "alt", "option":
			s.Alt = true
		case "mod":
			s.Mod = true
		case "":
			return s, false
		default:
			if s.Key != "" {
				return s, false
			}
			switch p {
			case "space":
				p = " "
			case "esc":
				p = "escape"
			}
			s.Key = p
		}
	}
	return s, s.Key != ""
}

type keyCondition struct {
	Type  string        `json:"type"`
	Name  string        `json:"name,omitempty"`
	Node  *keyCondition `json:"node,omitempty"`
	Left  *keyCondition `json:"left,omitempty"`
	Right *keyCondition `json:"right,omitempty"`
}

var keyToken = regexp.MustCompile(`^(?:[a-zA-Z_][a-zA-Z0-9_.-]*|&&|\|\||[!()])`)

type whenParser []string

func (p *whenParser) take(want string) bool {
	if len(*p) == 0 || (*p)[0] != want {
		return false
	}
	*p = (*p)[1:]
	return true
}

func (p *whenParser) expr(precedence, depth int) *keyCondition {
	if precedence < 2 {
		op, kind := "||", "or"
		if precedence == 1 {
			op, kind = "&&", "and"
		}
		left := p.expr(precedence+1, depth)
		for left != nil && p.take(op) {
			right := p.expr(precedence+1, depth)
			if right == nil {
				return nil
			}
			left = &keyCondition{Type: kind, Left: left, Right: right}
		}
		return left
	}
	if depth > 64 {
		return nil
	}
	not := 0
	for p.take("!") {
		not++
		if not > 64 {
			return nil
		}
	}
	var n *keyCondition
	if p.take("(") {
		n = p.expr(0, depth+1)
		if n == nil || !p.take(")") {
			return nil
		}
	} else {
		if len(*p) == 0 || strings.ContainsAny((*p)[0], "!&|()") {
			return nil
		}
		n = &keyCondition{Type: "identifier", Name: (*p)[0]}
		*p = (*p)[1:]
	}
	for range not {
		n = &keyCondition{Type: "not", Node: n}
	}
	return n
}

func parseWhen(s string) *keyCondition {
	var tokens whenParser
	for s = strings.TrimLeft(s, jsWhitespace); s != ""; {
		t := keyToken.FindString(s)
		if t == "" {
			return nil
		}
		tokens = append(tokens, t)
		s = strings.TrimLeft(s[len(t):], jsWhitespace)
	}
	node := tokens.expr(0, 0)
	if len(tokens) != 0 {
		return nil
	}
	return node
}

type resolvedKey struct {
	Command  string        `json:"command"`
	Shortcut keyShortcut   `json:"shortcut"`
	When     *keyCondition `json:"whenAst,omitempty"`
}

func (r keyRule) resolve() (resolvedKey, error) {
	s, ok := parseShortcut(r.Key)
	k := resolvedKey{Command: r.Command, Shortcut: s}
	if ok && r.When != "" {
		k.When = parseWhen(r.When)
		ok = k.When != nil
	}
	if !ok {
		return resolvedKey{}, errors.New("Invalid keybinding rule")
	}
	// Lowercasing can expand a Unicode key after the input passed its length check.
	if jsLength(s.Key) > 64 {
		return resolvedKey{}, errors.New("Expected a value with a length of at most 64\n  at [\"shortcut\"][\"key\"]")
	}
	return k, nil
}

// The contract also uses this order for the expected-value message on decoding failures.
var commandNames = strings.Fields(`
workspace.focusNext workspace.focusPrevious sidebar.toggle navigation.back navigation.forward
terminal.toggle terminal.split terminal.splitVertical terminal.new terminal.close
terminal.previous terminal.next rightPanel.toggle rightPanel.new threadPanel.toggle
rightPanel.toggleMaximized rightPanel.close view.reopenClosed pullRequest.copyNumber diff.toggle
preview.toggle preview.refresh preview.focusUrl preview.zoomIn preview.zoomOut
preview.resetZoom preview.find commandPalette.toggle filePicker.toggle projectSearch.toggle
usage.open theme.select appearance.cycle themeEditor.toggle composer.stash
composer.sendAlternate composer.sendBackground composer.sendAndNewThread composer.dictation composer.host
composer.cycleHost composer.effort composer.increaseEffort composer.decreaseEffort composer.mode
composer.workspace composer.previousWorktree composer.branch chat.new chat.newLocal
chat.newWithoutProject chat.find editor.openFavorite usage.cost usage.tokens
usage.limits usage.period.day usage.period.week usage.period.month usage.period.quarter
modelPicker.toggle modelPicker.previousProvider modelPicker.nextProvider modelPicker.jump.1 modelPicker.jump.2
modelPicker.jump.3 modelPicker.jump.4 modelPicker.jump.5 modelPicker.jump.6 modelPicker.jump.7
modelPicker.jump.8 modelPicker.jump.9 thread.stop thread.steerQueuedMessage thread.editQueuedMessage
thread.previous thread.next thread.copyReference thread.settle thread.pin
thread.regenerateTitle thread.undo thread.jump.1 thread.jump.2 thread.jump.3
thread.jump.4 thread.jump.5 thread.jump.6 thread.jump.7 thread.jump.8
thread.jump.9
`)
var scriptShortcut = regexp.MustCompile(`^script\.[a-z0-9][a-z0-9-]{0,23}\.run$`)
var commandExpectation = func() string {
	quoted := make([]string, len(commandNames))
	for i, s := range commandNames {
		quoted[i] = strconv.Quote(s)
	}
	return "Expected " + strings.Join(quoted, " | ")
}()

func decodeKeyRule(m object, prefix string, wire bool) (keyRule, error) {
	var r keyRule
	fieldError := func(key, why string) error { return errors.New(why + "\n  at " + settingPath(prefix, key)) }
	read := func(k string, limit int, optional bool) (string, error) {
		v, ok := m[k]
		if optional && (!ok || wire && v == nil) {
			return "", nil
		}
		if !ok {
			return "", fieldError(k, "Missing key")
		}
		s, ok := v.(string)
		if !ok {
			msg := "Expected string"
			if optional {
				if wire {
					msg += " | null"
				} else {
					msg += " | undefined"
				}
			}
			return "", fieldError(k, msg)
		}
		s = strings.Trim(s, jsWhitespace)
		if len(s) == 0 {
			return "", fieldError(k, "Expected a value with a length of at least 1")
		}
		if jsLength(s) > limit {
			return "", fieldError(k, fmt.Sprintf("Expected a value with a length of at most %d", limit))
		}
		return s, nil
	}
	if m == nil {
		return r, errors.New("Expected object")
	}
	var err error
	if r.Key, err = read("key", 64, false); err != nil {
		return r, err
	}
	v, exists := m["command"]
	if !exists {
		return r, fieldError("command", "Missing key")
	}
	var ok bool
	if r.Command, ok = v.(string); !ok {
		return r, fieldError("command", commandExpectation+" | string")
	}
	if !slices.Contains(commandNames, r.Command) && !scriptShortcut.MatchString(r.Command) {
		return r, fmt.Errorf("%s\n%s", fieldError("command", commandExpectation), fieldError("command", "Expected a string matching template literal parts"))
	}
	r.When, err = read("when", 256, true)
	return r, err
}

func (s keyShortcut) spelling() string {
	var parts []string
	for _, modifier := range []struct {
		name   string
		active bool
	}{{"mod", s.Mod}, {"meta", s.Meta}, {"ctrl", s.Ctrl}, {"alt", s.Alt}, {"shift", s.Shift}} {
		if modifier.active {
			parts = append(parts, modifier.name)
		}
	}
	key := s.Key
	if key == " " {
		key = "space"
	}
	return strings.Join(append(parts, key), "+")
}
func (n *keyCondition) spelling() string {
	switch n.Type {
	case "identifier":
		return n.Name
	case "not":
		return "!(" + n.Node.spelling() + ")"
	case "and":
		return "(" + n.Left.spelling() + " && " + n.Right.spelling() + ")"
	default:
		return "(" + n.Left.spelling() + " || " + n.Right.spelling() + ")"
	}
}
func (r keyRule) identity() keyRule {
	if s, ok := parseShortcut(r.Key); ok {
		r.Key = s.spelling()
	}
	if n := parseWhen(r.When); n != nil {
		r.When = n.spelling()
	}
	return r
}
