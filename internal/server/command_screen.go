package server

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"golang.org/x/text/width"
)

const commandScreenLimit = 64 << 10

type commandSpan struct{ pen, text string }
type commandLine []commandSpan

func commandWidth(r rune) int {
	if r < 128 {
		return 1
	}
	if unicode.Is(unicode.M, r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r) {
		return 0
	}
	switch width.LookupRune(r).Kind() {
	case width.EastAsianWide, width.EastAsianFullwidth:
		return 2
	}
	return 1
}

func columns(s string) int {
	w := 0
	for _, r := range s {
		w += commandWidth(r)
	}
	return w
}
func (l commandLine) cells(from, to int) commandLine {
	if from >= to {
		return nil
	}
	var result commandLine
	col, base := 0, 0
	for _, span := range l {
		var kept strings.Builder
		for _, r := range span.text {
			w := commandWidth(r)
			if w > 0 {
				base = col
			}
			end := col + w
			if base >= from && base < to && end <= to {
				kept.WriteRune(r)
			} else if n := min(end, to) - max(col, from); n > 0 {
				kept.WriteString(strings.Repeat(" ", n))
			}
			col = end
		}
		if kept.Len() > 0 {
			result = append(result, commandSpan{span.pen, kept.String()})
		}
	}
	return result
}

func (l commandLine) render() string {
	var b strings.Builder
	current := ""
	for _, span := range l {
		if span.pen != current {
			b.WriteString(commandSGR(span.pen))
			current = span.pen
		}
		b.WriteString(span.text)
	}
	if current != "" {
		b.WriteString(commandSGR(""))
	}
	return b.String()
}

func commandSGR(pen string) string {
	if pen == "" {
		return "\x1b[0m"
	}
	return "\x1b[0;" + pen + "m"
}

type commandRow struct {
	commandLine
	cols, units int
}

func (r *commandRow) measure() {
	r.cols, r.units = 0, 0
	for _, span := range r.commandLine {
		r.cols += columns(span.text)
		r.units += jsLength(span.text)
	}
}

func (r *commandRow) trim(excess int) int {
	removed := 0
	for len(r.commandLine) > 0 && excess > 0 {
		first := &r.commandLine[0]
		if len(first.text) == 0 {
			r.commandLine = r.commandLine[1:]
			continue
		}
		i := 0
		for i < len(first.text) {
			ch, n := utf8.DecodeRuneInString(first.text[i:])
			if excess <= 0 && commandWidth(ch) > 0 {
				break
			}
			units := utf16.RuneLen(ch)
			excess -= units
			r.units -= units
			removed += commandWidth(ch)
			i += n
		}
		first.text = first.text[i:]
		if first.text == "" {
			r.commandLine = r.commandLine[1:]
		}
	}
	r.cols -= removed
	return removed
}

type commandCursor struct{ row, col int }
type commandScreen struct {
	lines   []commandRow
	history strings.Builder
	commandCursor
	saved        *commandCursor
	style        [8]string
	pen, pending string
	cut          bool
}

func (s *commandScreen) write(value string) {
	if value == "" {
		return
	}
	r := &s.lines[s.row]
	l := r.commandLine
	w := r.cols
	n := columns(value)
	if s.col < w {
		right := l.cells(s.col+n, w)
		left := l.cells(0, s.col)
		l = append(left, commandSpan{s.pen, value})
		l = append(l, right...)
		r.commandLine = l
		r.measure()
	} else {
		if s.col > w {
			l = append(l, commandSpan{text: strings.Repeat(" ", s.col-w)})
		}
		l = append(l, commandSpan{s.pen, value})
		r.commandLine = l
		r.cols = s.col + n
		r.units += jsLength(value) + s.col - w
	}
	s.col += n
	if len(l) > 2048 {
		keep := len(l) - 256
		var b strings.Builder
		for _, span := range l[:keep] {
			b.WriteString(span.text)
		}
		r.commandLine = append(commandLine{{text: b.String()}}, l[keep:]...)
	}
	if r.units > commandScreenLimit {
		s.col = max(0, s.col-r.trim(r.units-commandScreenLimit))
		s.cut = true
	}
}

func (s *commandScreen) scroll() {
	s.history.WriteString(s.lines[0].render())
	s.history.WriteByte('\n')
	if s.history.Len() > 2*commandScreenLimit {
		h, cut := commandOutputTail(s.history.String(), commandScreenLimit, false)
		s.history.Reset()
		s.history.WriteString(h)
		s.cut = s.cut || cut
	}
	s.lines = slices.Delete(s.lines, 0, 1)
	s.row--
	if s.saved != nil {
		s.saved.row = max(0, s.saved.row-1)
	}
}

func (s *commandScreen) newline() {
	s.col = 0
	s.row++
	if s.row == len(s.lines) {
		s.lines = append(s.lines, commandRow{})
	}
	if len(s.lines) > 64 {
		s.scroll()
	}
}

func (s *commandScreen) move(row, col int) {
	s.row = min(max(0, row), len(s.lines)-1)
	s.col = min(max(0, col), 2*commandScreenLimit)
}

func (s *commandScreen) erase(mode int) {
	r := &s.lines[s.row]
	l := r.commandLine
	w := r.cols
	switch mode {
	case 0:
		r.commandLine = l.cells(0, s.col)
	case 1:
		r.commandLine = append(commandLine{{text: strings.Repeat(" ", min(w, s.col+1))}}, l.cells(s.col+1, w)...)
	case 2:
		r.commandLine = nil
	}
	r.measure()
}

func commandParams(raw string) []int {
	var nums []int
	const awaitingMode = -1
	remaining := 0
	for part := range strings.SplitSeq(raw, ";") {
		fields := strings.Split(part, ":")
		head, _ := strconv.Atoi(fields[0])
		nums = append(nums, head)
		if remaining > 0 {
			remaining--
			continue
		}
		offset := 1
		if remaining == awaitingMode {
			remaining = 0
		} else if head == 38 || head == 48 || head == 58 {
			if len(fields) == 1 {
				remaining = awaitingMode
				continue
			}
			offset = 2
		} else {
			if head == 4 && len(fields) > 1 && fields[1] == "0" {
				nums[len(nums)-1] = 24
			}
			continue
		}
		mode := head
		if offset == 2 {
			mode, _ = strconv.Atoi(fields[1])
			nums = append(nums, mode)
		}
		count := 0
		if mode == 2 {
			count = 3
		} else if mode == 5 {
			count = 1
		}
		if len(fields) == 1 {
			remaining = count
			continue
		}
		if mode == 2 && len(fields) >= offset+4 {
			offset++
		}
		for _, part := range fields[offset:min(len(fields), offset+count)] {
			n, _ := strconv.Atoi(part)
			nums = append(nums, n)
		}
	}
	return nums
}

func (s *commandScreen) color(nums []int) {
	for i := 0; i < len(nums); i++ {
		n := nums[i]
		switch {
		case n == 0:
			s.style = [8]string{}
		case n >= 1 && n <= 4:
			s.style[n-1] = strconv.Itoa(n)
		case n == 7:
			s.style[4] = "7"
		case n == 9:
			s.style[5] = "9"
		case n == 22:
			s.style[0], s.style[1] = "", ""
		case n == 23 || n == 24:
			s.style[n-21] = ""
		case n == 27:
			s.style[4] = ""
		case n == 29:
			s.style[5] = ""
		case n == 39:
			s.style[6] = ""
		case n == 49:
			s.style[7] = ""
		case n >= 30 && n <= 37 || n >= 90 && n <= 97:
			s.style[6] = strconv.Itoa(n)
		case n >= 40 && n <= 47 || n >= 100 && n <= 107:
			s.style[7] = strconv.Itoa(n)
		case n == 38 || n == 48 || n == 58:
			if i+1 >= len(nums) {
				continue
			}
			i++
			mode := nums[i]
			var code string
			switch mode {
			case 5:
				if i+1 < len(nums) {
					i++
					if nums[i] >= 0 && nums[i] <= 255 {
						code = fmt.Sprintf("%d;5;%d", n, nums[i])
					}
				}
			case 2:
				if i+3 < len(nums) {
					code = fmt.Sprintf("%d;2;%d;%d;%d", n, nums[i+1]&255, nums[i+2]&255, nums[i+3]&255)
				}
				i += 3
			}
			if code != "" && n != 58 {
				if n == 38 {
					s.style[6] = code
				} else {
					s.style[7] = code
				}
			}
		}
	}
	var parts []string
	for _, p := range s.style {
		if p != "" {
			parts = append(parts, p)
		}
	}
	s.pen = strings.Join(parts, ";")
}

func (s *commandScreen) escape(seq string) {
	switch seq {
	case "\x1b7":
		pos := s.commandCursor
		s.saved = &pos
	case "\x1b8":
		if s.saved != nil {
			s.move(s.saved.row, s.saved.col)
		}
	case "\x1bM":
		s.move(s.row-1, s.col)
	}
	if len(seq) < 3 || seq[1] != '[' {
		return
	}
	raw := seq[2 : len(seq)-1]
	if strings.Trim(raw, "0123456789;:") != "" || seq[len(seq)-1] != 'm' && strings.Contains(raw, ":") {
		return
	}
	n := commandParams(raw)
	count := min(max(1, n[0]), 2*commandScreenLimit)
	switch seq[len(seq)-1] {
	case 'm':
		s.color(n)
	case 'A':
		s.move(s.row-count, s.col)
	case 'B':
		s.move(s.row+count, s.col)
	case 'C':
		s.move(s.row, s.col+count)
	case 'D':
		s.move(s.row, s.col-count)
	case 'E':
		s.move(s.row+count, 0)
	case 'F':
		s.move(s.row-count, 0)
	case 'G':
		s.move(s.row, count-1)
	case 'H', 'f':
		col := 0
		if len(n) > 1 {
			col = min(n[1], 2*commandScreenLimit) - 1
		}
		s.move(count-1, col)
	case 'K':
		s.erase(n[0])
	case 'J':
		switch n[0] {
		case 0:
			s.erase(0)
			s.lines = s.lines[:s.row+1]
		case 1:
			clear(s.lines[:s.row])
			s.erase(1)
		case 2:
			s.lines = []commandRow{{}}
			s.move(0, 0)
		case 3:
			if s.history.Len() > 0 {
				s.cut = true
				s.history.Reset()
			}
		}
	case 's':
		pos := s.commandCursor
		s.saved = &pos
	case 'u':
		if s.saved != nil {
			s.move(s.saved.row, s.saved.col)
		}
	}
}

func commandEscapeSize(text string) int {
	if len(text) < 2 {
		return 0
	}
	switch text[1] {
	case '[':
		for i := 2; i < len(text); i++ {
			c := text[i]
			if c == 27 {
				return i
			}
			if c == 24 || c == 26 || c >= 64 && c <= 126 {
				return i + 1
			}
		}
	case ']', 'P', 'X', '_', '^':
		for i := 2; i < len(text); i++ {
			switch text[i] {
			case 7, 24, 26:
				return i + 1
			case '\n':
				return i
			case 27:
				if i+1 == len(text) {
					return 0
				}
				if text[i+1] == '\\' {
					return i + 2
				}
				return i
			}
		}
	default:
		i := 1
		for i < len(text) && text[i] >= 32 && text[i] <= 47 {
			i++
		}
		if i < len(text) {
			if i > 1 && (text[i] < 48 || text[i] > 126) {
				return i
			}
			_, n := utf8.DecodeRuneInString(text[i:])
			return i + n
		}
	}
	return 0
}

func (s *commandScreen) feed(text string) {
	text = s.pending + text
	s.pending = ""
	defer s.boundWindow()
	start := 0
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		if r == '\t' || r >= 32 && (r < 127 || r > 159) {
			i += size
			continue
		}
		s.write(text[start:i])
		switch r {
		case '\r':
			s.col = 0
		case '\b':
			s.col = max(0, s.col-1)
		case '\n':
			s.newline()
		case 27:
			size = commandEscapeSize(text[i:])
			if size == 0 {
				s.pending = text[i:]
				if len(s.pending) > 64 {
					pending := s.pending
					s.pending = ""
					if len(pending) > 1 && strings.ContainsRune("]PX_^", rune(pending[1])) {
						s.pending = pending[:2]
						if strings.HasSuffix(pending, "\x1b") {
							s.pending += "\x1b"
						}
					}
				}
				return
			}
			s.escape(text[i : i+size])
		}
		i += size
		start = i
	}
	s.write(text[start:])
}

func (s *commandScreen) boundWindow() {
	total := 0
	for _, r := range s.lines {
		total += r.units
	}
	for total > commandScreenLimit && s.row > 0 {
		total -= s.lines[0].units
		s.scroll()
	}
	budget := commandScreenLimit
	for i := range s.lines {
		r := &s.lines[i]
		if i > s.row && r.units > budget {
			r.trim(r.units - budget)
			s.cut = true
		}
		budget = max(0, budget-r.units)
	}
	if s.history.Len() > commandScreenLimit {
		if tail, cut := commandOutputTail(s.history.String(), commandScreenLimit, false); cut {
			s.history.Reset()
			s.history.WriteString(tail)
			s.cut = true
		}
	}
}

// Resume frames include cursor and pen state so subsequent raw appends can redraw earlier text.
func (s *commandScreen) display() (text, resume string, cut bool) {
	full := s.output(false)
	text, cut = commandOutputTail(full, commandScreenLimit, false)
	resume = s.output(true)
	return text, resume, cut || s.cut
}

func (s *commandScreen) output(resume bool) string {
	lines := make([]string, len(s.lines))
	for i, l := range s.lines {
		lines[i] = l.render()
	}
	history := s.history.String()
	if resume && history != "" && len(lines) < 64 {
		history += strings.Repeat("\n", 63) + "\x1b[2J"
	}
	value := history + strings.Join(lines, "\n")
	if !resume {
		return value
	}
	last := len(lines) - 1
	cursor := func(p commandCursor) string {
		up := ""
		if p.row < last {
			up = fmt.Sprintf("\x1b[%dA", last-p.row)
		}
		return up + fmt.Sprintf("\x1b[%dG", p.col+1)
	}
	if saved := s.saved; saved != nil {
		if saved.row > last {
			extra := saved.row - last
			value += strings.Repeat("\n", extra) + fmt.Sprintf("\x1b[%dG\x1b7\x1b[%dA\x1b[%dG\x1b[J", saved.col+1, extra, s.lines[last].cols+2)
		} else {
			value += cursor(*saved) + "\x1b7"
			if saved.row < last {
				value += fmt.Sprintf("\x1b[%dB", last-saved.row)
			}
		}
	}
	if s.saved != nil || s.row < last || s.col != s.lines[s.row].cols {
		value += cursor(s.commandCursor)
	}
	if s.pen != "" {
		value += commandSGR(s.pen)
	}
	return value + s.pending
}
