package document

import "strings"

var encodeName = strings.NewReplacer("_t3", "_t3t", ":", "_t3c")
var decodeName = strings.NewReplacer("_t3t", "_t3", "_t3c", ":")

// encoding/xml parses qualified names even in RawToken mode. The release
// uses XML Name syntax with namespaces disabled, which also admits multiple
// colons. Preserve those names and normalize literal attribute whitespace
// before the decoder expands numeric character references.
func xmlInput(source string) string {
	var out strings.Builder
	last := 0
	replace := func(start, end int, value string) {
		out.WriteString(source[last:start])
		out.WriteString(value)
		last = end
	}
	for pos := 0; pos < len(source); {
		at := strings.IndexByte(source[pos:], '<')
		if at < 0 {
			break
		}
		start := pos + at
		pos = start + 1
		var closing string
		switch {
		case strings.HasPrefix(source[start:], "<!--"):
			closing = "-->"
		case strings.HasPrefix(source[start:], "<![CDATA["):
			closing = "]]>"
		case strings.HasPrefix(source[start:], "<?"):
			closing = "?>"
		case strings.HasPrefix(source[start:], "<!"):
			pos = directiveEnd(source, pos+1)
			continue
		}
		if closing != "" {
			end := strings.Index(source[pos:], closing)
			if end < 0 {
				break
			}
			pos += end + len(closing)
			continue
		}
		for pos < len(source) && source[pos] != '>' {
			switch source[pos] {
			case ' ', '\t', '\r', '\n', '/', '=':
				pos++
			case '\'', '"':
				quote := source[pos]
				pos++
				for pos < len(source) && source[pos] != quote {
					from := pos
					ch := source[pos]
					pos++
					if ch == '\r' && pos < len(source) && source[pos] == '\n' {
						pos++
					}
					if ch == '\r' || ch == '\n' || ch == '\t' {
						replace(from, pos, " ")
					}
				}
				if pos < len(source) {
					pos++
				}
			default:
				from := pos
				end := strings.IndexAny(source[pos:], " \t\n\r/=>'\x22")
				if end < 0 {
					pos = len(source)
				} else {
					pos += end
				}
				name := source[from:pos]
				if strings.Contains(name, "_t3") || strings.Count(name, ":") > 1 || strings.HasPrefix(name, ":") || strings.HasSuffix(name, ":") {
					replace(from, pos, encodeName.Replace(name))
				}
			}
		}
		if pos < len(source) {
			pos++
		}
	}
	if last == 0 {
		return source
	}
	out.WriteString(source[last:])
	return out.String()
}
func directiveEnd(source string, pos int) int {
	var quote byte
	depth := 0
	for pos < len(source) {
		c := source[pos]
		pos++
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '<' && strings.HasPrefix(source[pos:], "!--") {
			end := strings.Index(source[pos+3:], "-->")
			if end < 0 {
				return len(source)
			}
			pos += 3 + end + 3
			continue
		}
		switch c {
		case '"', '\'':
			quote = c
		case '[':
			depth++
		case ']':
			if depth > 0 {
				depth--
			}
		case '>':
			if depth == 0 {
				return pos
			}
		}
	}
	return pos
}
func splitName(s string) (string, string) {
	if i := strings.LastIndexByte(s, ':'); i >= 0 {
		return s[:i], s[i+1:]
	}
	return "", s
}
