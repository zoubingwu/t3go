package server

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

const citationOpen = "[Assistant quote]("
const jsWhitespace = " \t\n\v\f\r\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000\ufeff"

var citationLink = regexp.MustCompile(`\[Assistant quote\]\(t3-citation://v1/[^)` + jsWhitespace + `]+\)`)
var escapedLabel = regexp.MustCompile(`\\([[:punct:]])|&#9[13];`)
var citationOffset = regexp.MustCompile(`^[0-9]{1,16}$`)

func jsLength(value string) int {
	n := 0
	for _, r := range value {
		n += utf16.RuneLen(r)
	}
	return n
}
func messageSearchText(text string) any {
	if readable, changed := decodeSearchText(text); changed {
		return readable
	}
	return nil
}

func readableMessage(value string) string {
	plain, _ := decodeSearchText(value)
	return plain
}

func decodeSearchText(value string) (string, bool) {
	text := citationLink.ReplaceAllStringFunc(value, readableCitation)
	changed := text != value
	var plain strings.Builder
	start := 0
	var brackets []int
	for i := 0; i < len(text); i++ {
		switch text[i] {
		case '\\':
			if i+1 < len(text) && text[i+1] != '\n' && text[i+1] != '\r' {
				i++
			}
		case '\r', '\n':
			brackets = brackets[:0]
		case '`':
			end := i + 1
			for end < len(text) && text[end] == '`' {
				end++
			}
			line, _, _ := strings.Cut(text[end:], "\n")
			if n := strings.Index(line, text[i:end]); n >= 0 {
				i = end + n + end - i - 1
			} else {
				i = end - 1
			}
		case '[':
			brackets = append(brackets, i)
		case ']':
			if len(brackets) == 0 {
				continue
			}
			open := brackets[len(brackets)-1]
			brackets = brackets[:len(brackets)-1]
			if i+1 >= len(text) || text[i+1] != '(' {
				continue
			}
			end := linkDestinationEnd(text, i+2)
			if end < 0 {
				continue
			}
			label := text[open+1 : i]
			decoded := escapedLabel.ReplaceAllStringFunc(label, decodeLabelEscape)
			changed = changed || label != decoded
			if open > start && text[open-1] == '!' {
				open--
			}
			plain.WriteString(text[start:open])
			plain.WriteString(decoded)
			start = end + 1
			i = end
			brackets = brackets[:0]
		}
	}
	if start == 0 {
		return text, changed
	}
	plain.WriteString(text[start:])
	return plain.String(), changed
}

func decodeLabelEscape(escape string) string {
	switch escape {
	case "&#91;":
		return "["
	case "&#93;":
		return "]"
	default:
		return escape[1:]
	}
}

func linkDestinationEnd(text string, start int) int {
	depth := 0
	for i := start; i < len(text); i++ {
		switch text[i] {
		case '\n', '\r':
			return -1
		case '\\':
			i++
		case '(':
			depth++
			if depth > 32 {
				return -1
			}
		case ')':
			if depth == 0 {
				return i
			}
			depth--
		}
	}
	return -1
}

type assistantCitation struct {
	Version       int     `json:"version"`
	EnvironmentID string  `json:"environmentId"`
	ThreadID      string  `json:"threadId"`
	MessageID     string  `json:"messageId"`
	Text          string  `json:"text"`
	Comment       *string `json:"comment,omitempty"`
	Start         int64   `json:"start"`
	End           int64   `json:"end"`
	Prefix        string  `json:"prefix"`
	Suffix        string  `json:"suffix"`
}

func readableCitation(link string) string {
	c := parseCitation(link)
	if c == nil {
		return link
	}
	if c.Comment != nil {
		return c.Text + "\nComment: " + *c.Comment
	}
	return c.Text
}
func parseCitation(link string) *assistantCitation {
	href := link[len(citationOpen) : len(link)-1]
	if jsLength(href) > 9*(8000+8000+3*4096+2*32)+1000 {
		return nil
	}
	u, err := url.Parse(href)
	if err != nil || u.Host != "v1" || u.Fragment != "" {
		return nil
	}
	parts := strings.Split(strings.TrimPrefix(u.EscapedPath(), "/"), "/")
	if len(parts) != 3 {
		return nil
	}
	for i, part := range parts {
		id, err := url.PathUnescape(part)
		if err != nil || !utf8.ValidString(id) || id == "." || id == ".." {
			return nil
		}
		id = strings.Trim(id, jsWhitespace)
		parts[i] = id
		if id == "" || jsLength(id) > 4096 {
			return nil
		}
	}
	params := citationParams(u.RawQuery)
	if len(params) != 5 && len(params) != 6 {
		return nil
	}
	for _, key := range []string{"text", "prefix", "suffix", "start", "end"} {
		if len(params[key]) != 1 {
			return nil
		}
	}
	comment, present := params["comment"]
	if present && (len(comment) != 1 || jsLength(comment[0]) > 8000) || !present && len(params) != 5 {
		return nil
	}
	first, last := params.Get("start"), params.Get("end")
	if !citationOffset.MatchString(first) || !citationOffset.MatchString(last) {
		return nil
	}
	start, _ := strconv.ParseInt(first, 10, 64)
	end, _ := strconv.ParseInt(last, 10, 64)
	text := params.Get("text")
	if end <= start || end > 9007199254740991 || jsLength(text) > 8000 || strings.Trim(text, jsWhitespace) == "" || jsLength(params.Get("prefix")) > 32 || jsLength(params.Get("suffix")) > 32 {
		return nil
	}
	c := &assistantCitation{Version: 1, EnvironmentID: parts[0], ThreadID: parts[1], MessageID: parts[2], Text: text, Start: start, End: end, Prefix: params.Get("prefix"), Suffix: params.Get("suffix")}
	if present {
		c.Comment = &comment[0]
	}
	return c
}

// Web URLSearchParams keeps stray percent signs and treats ';' like ordinary text.
func citationParams(query string) url.Values {
	decode := func(input string) string {
		if decoded, err := url.QueryUnescape(input); err == nil {
			return strings.ToValidUTF8(decoded, "�")
		}
		var result strings.Builder
		for i := 0; i < len(input); i++ {
			switch input[i] {
			case '+':
				result.WriteByte(' ')
			case '%':
				if i+3 <= len(input) {
					if decoded, err := url.PathUnescape(input[i : i+3]); err == nil && len(decoded) == 1 {
						result.WriteByte(decoded[0])
						i += 2
						continue
					}
				}
				result.WriteByte('%')
			default:
				result.WriteByte(input[i])
			}
		}
		return strings.ToValidUTF8(result.String(), "�")
	}
	params := url.Values{}
	for part := range strings.SplitSeq(query, "&") {
		if part != "" {
			key, val, _ := strings.Cut(part, "=")
			params.Add(decode(key), decode(val))
		}
	}
	return params
}
