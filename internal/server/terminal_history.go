package server

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

const terminalHistoryBytes = 8 << 20
const inheritedInputReset = "\x1b[?1049h\x1b[<100u\x1b[=0;1u\x1b[?1049l\x1b[?1;9;66;67;1000;1002;1003;1004;1005;1006;1015;2004l\x1b[?25;1035;1036h\x1b[<100u\x1b[=0;1u\x1b[>4m"

var screenMode = regexp.MustCompile("\x1b(?:\\[\\?([0-9;]+)([hl])|c)")
var legacyTerminalName = regexp.MustCompile("[^a-zA-Z0-9._-]")
var csiQuery = regexp.MustCompile("^(?:.*n|[0-9;?]*R|[>=0-9;?]*c|[0-9;?]*\\$[py]|>[0-9;]*q|\\?.*u)$")
var dcsQuery = regexp.MustCompile("^[01]?[$+][qr]")
var oscColor = regexp.MustCompile("^(?:10|11|12);(?:\\?|rgb:)")
var oscSetter = regexp.MustCompile("(?i)^\\d+;rgb:[0-9a-f]{1,4}/[0-9a-f]{1,4}/[0-9a-f]{1,4}$")
var oscReply = regexp.MustCompile("(?i);rgb:[0-9a-f]{4}/[0-9a-f]{4}/[0-9a-f]{4}$")

func dropTerminalQuery(seq string) bool {
	switch seq[1] {
	case '[':
		return csiQuery.MatchString(seq[2:])
	case 'P':
		return dcsQuery.MatchString(seq[2:])
	case ']':
		body := strings.TrimSuffix(strings.TrimSuffix(seq[2:], "\a"), "\x1b\\")
		if oscColor.MatchString(body) {
			return !oscSetter.MatchString(body) || oscReply.MatchString(body)
		}
		fields := strings.FieldsFunc(body, func(c rune) bool { return c == ';' })
		if len(fields) < 3 || len(fields)%2 == 0 || fields[0] != "4" {
			return false
		}
		for i := 2; i < len(fields); i += 2 {
			if fields[i] != "?" {
				return false
			}
		}
		return true
	}
	return false
}

// Keep unfinished controls between PTY reads. Live viewers get the original bytes.
func terminalVisible(pending, data string) (string, string) {
	data = pending + data
	var out strings.Builder
	for {
		start := strings.IndexByte(data, 27)
		if start < 0 {
			return out.String() + data, ""
		}
		out.WriteString(data[:start])
		data = data[start:]
		if len(data) < 2 {
			return out.String(), data
		}
		end := 2
		switch data[1] {
		case '[':
			for end < len(data) && (data[end] < 0x40 || data[end] > 0x7e) && data[end] != 27 && data[end] != 24 && data[end] != 26 {
				end++
			}
			if end == len(data) {
				return out.String(), heldTerminalSequence(data)
			}
			if data[end] != 27 {
				end++
			}
		case 'P', ']', 'X', '^', '_':
			for end < len(data) && data[end] != 27 && data[end] != 24 && data[end] != 26 && !(data[1] == ']' && data[end] == 7) {
				end++
			}
			if end == len(data) || data[end] == 27 && end+1 == len(data) {
				return out.String(), heldTerminalSequence(data)
			}
			if strings.HasPrefix(data[end:], "\x1b\\") {
				end += 2
			} else if data[end] != 27 {
				end++
			}
		default:
			for end <= len(data) && data[end-1] >= 0x20 && data[end-1] < 0x30 {
				end++
			}
			if end > len(data) {
				return out.String(), heldTerminalSequence(data)
			}
		}
		if !dropTerminalQuery(data[:end]) {
			out.WriteString(data[:end])
		}
		data = data[end:]
	}
}
func heldTerminalSequence(s string) string {
	if len(s) > 512<<10 {
		return s[:2]
	}
	return s
}
func terminalTail(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	i := len(s) - limit
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return s[i:]
}

type terminalHistory struct {
	parts               []string
	size, breaks, state int
}

func (h *terminalHistory) add(s string) {
	if s == "" {
		return
	}
	h.parts = append(h.parts, s)
	h.size += len(s)
	h.breaks += strings.Count(s, "\n")
	excess := h.breaks - 5000
	if !strings.HasSuffix(s, "\n") {
		excess++
	}
	for (excess > 0 || h.size > terminalHistoryBytes || h.state != termGround) && len(h.parts) > 0 {
		first := h.parts[0]
		i := 0
		for excess > 0 {
			j := strings.IndexByte(first[i:], '\n')
			if j < 0 {
				i = len(first)
				break
			}
			i += j + 1
			excess--
		}
		i = max(i, min(len(first), h.size-terminalHistoryBytes))
		for i < len(first) && !utf8.RuneStart(first[i]) {
			i++
		}
		h.state = terminalStateAfter(h.state, first[:i])
		for h.state != termGround && i < len(first) {
			ch, n := utf8.DecodeRuneInString(first[i:])
			h.state, _, _ = nextTerminalState(h.state, ch)
			i += n
		}
		h.size -= i
		h.breaks -= strings.Count(first[:i], "\n")
		if i == len(first) {
			h.parts[0] = ""
			h.parts = h.parts[1:]
		} else {
			h.parts[0] = first[i:]
		}
	}
}
func (h *terminalHistory) value() string { return strings.Join(h.parts, "") }
func inheritedHistory(s string) string {
	if !strings.Contains(s, "\x1b") {
		return terminalTail(s, 512<<10)
	}
	s, _ = retainTerminal(s, (512<<10)-len(inheritedInputReset)-len("\x1b7\x1b[?1049l"))
	if !strings.Contains(s, "\x1b") {
		return s
	}
	mode := 0
	for _, v := range screenMode.FindAllStringSubmatch(s, -1) {
		if v[2] == "" {
			mode = 0
			continue
		}
		for n := range strings.SplitSeq(v[1], ";") {
			if n == "47" || n == "1047" || n == "1049" {
				if v[2] == "l" {
					mode = 0
				} else if mode == 0 {
					mode, _ = strconv.Atoi(n)
				}
			}
		}
	}
	if mode != 0 {
		s += "\x1b7\x1b[?" + strconv.Itoa(mode) + "l"
	}
	return s + inheritedInputReset
}
func terminalEncoded(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
func terminalHash(s string) string {
	v := sha256.Sum256([]byte(s))
	return base64.RawURLEncoding.EncodeToString(v[:])
}
func (k terminalKey) names() []string {
	name := "terminal_" + terminalEncoded(k.thread)
	if k.id != "term-1" {
		name += "_" + terminalEncoded(k.id)
	}
	name += ".log"
	names := []string{name}
	if len(name) > 143 {
		hashed := "terminal_sha256." + terminalHash(k.thread)
		if k.id != "term-1" {
			hashed += "_" + terminalHash(k.id)
		}
		names = append([]string{hashed + ".log"}, names...)
	}
	legacy := legacyTerminalName.ReplaceAllString(k.thread, "_")
	if k.id == "term-1" && !strings.HasPrefix(strings.ToLower(legacy), "terminal_") {
		names = append(names, legacy+".log")
	}
	return names
}
func (m *terminalManager) loadHistory(k terminalKey) (terminalHistory, error) {
	var h terminalHistory
	names := k.names()
	for _, name := range names {
		if len(name) > 255 {
			continue
		}
		file := filepath.Join(m.dir, name)
		f, e := os.Open(file)
		if errors.Is(e, os.ErrNotExist) {
			continue
		}
		if e != nil {
			return h, e
		}
		st, e := f.Stat()
		if e == nil && st.Size() > terminalHistoryBytes {
			_, e = f.Seek(st.Size()-terminalHistoryBytes, 0)
		}
		var b []byte
		if e == nil {
			b, e = io.ReadAll(io.LimitReader(f, terminalHistoryBytes))
		}
		f.Close()
		if e != nil {
			return h, e
		}
		h.add(inheritedHistory(strings.ToValidUTF8(string(b), "�")))
		if name != names[0] {
			if e = os.Rename(file, filepath.Join(m.dir, names[0])); e != nil {
				return h, e
			}
		}
		break
	}
	return h, nil
}
