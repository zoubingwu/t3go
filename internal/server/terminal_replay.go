package server

import (
	"strings"
	"unicode/utf8"
)

// Track the parser state at a cut so replay cannot print the tail of an escape sequence.
const (
	termGround = iota
	termEscape
	termIntermediate
	termCSI
	termDCS
	termString
	termOSC
)

func nextTerminalState(state int, ch rune) (next int, control string, replacements int) {
	if ch == 27 {
		return termEscape, "", 0
	}
	if ch == 24 || ch == 26 || state == termGround {
		return termGround, "", 0
	}
	if ch < 128 {
		switch state {
		case termEscape:
			switch {
			case ch < 32 || ch == 127:
				return state, "", 0
			case ch < 48:
				return termIntermediate, "", 0
			}
			switch ch {
			case '[':
				return termCSI, "", 0
			case ']':
				return termOSC, "", 0
			case 'P':
				return termDCS, "", 0
			case 'X', '^', '_':
				return termString, "", 0
			}
			return termGround, "", 0
		case termIntermediate:
			if ch >= 48 && ch != 127 {
				return termGround, "", 0
			}
		case termCSI:
			if ch >= 64 && ch != 127 {
				return termGround, "", 0
			}
		case termOSC:
			if ch == 7 {
				return termGround, "", 0
			}
		}
		return state, "", 0
	}
	if state == termOSC {
		return state, "", 0
	}
	var b [utf8.UTFMax]byte
	n := utf8.EncodeRune(b[:], ch)
	for i := 1; i < n; i++ {
		c := b[i]
		switch {
		case c >= 0xa0:
			continue
		case c == 0x9d:
			return termOSC, "", 0
		case c == 0x90:
			state = termDCS
		case c == 0x9b:
			state = termCSI
		case c == 0x98 || c >= 0x9e:
			state = termString
		default:
			if c == 0x84 || c == 0x85 || c == 0x88 || c == 0x8d {
				control = string([]byte{27, c - 0x40})
			}
			return termGround, control, n - i - 1
		}
	}
	return state, "", 0
}
func terminalState(s string) int {
	return terminalStateAfter(termGround, s)
}
func terminalStateAfter(state int, s string) int {
	if i := strings.LastIndexByte(s, 27); i >= 0 {
		state = termEscape
		s = s[i+1:]
	}
	if state == termGround {
		return state
	}
	for _, ch := range s {
		state, _, _ = nextTerminalState(state, ch)
		if state == termGround {
			return state
		}
	}
	return state
}
func retainTerminal(s string, limit int) (string, int) {
	if limit < 0 || len(s) <= limit {
		return s, termGround
	}
	rest := terminalTail(s, limit)
	state := terminalState(s[:len(s)-len(rest)])
	var controls string
	var replacements int
	for state != termGround && rest != "" {
		ch, n := utf8.DecodeRuneInString(rest)
		rest = rest[n:]
		state, controls, replacements = nextTerminalState(state, ch)
	}
	if controls != "" || replacements != 0 {
		budget := max(0, (limit-len(rest)-len(controls))/3)
		rest = controls + strings.Repeat("�", min(budget, replacements)) + rest
	}
	if rest != "" {
		return rest, termGround
	}
	if i := strings.LastIndexByte(s, 27); i >= 0 {
		state = terminalState(s[i:])
		if state != 0 && len(s)-i <= limit {
			return s[i:], termGround
		}
		return "", state
	}
	return "", termGround
}
