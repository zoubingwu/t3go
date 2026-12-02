package server

import (
	"regexp"
	"strings"
)

// Only addresses in actual CSS functions matter. Quoted text and comments can
// contain example selectors or URLs without making a request.
const cssEscape = `\\(?:[[:xdigit:]]{1,6}(?:\r\n|[\n\r\f])?|\r\n|[^[:xdigit:]])`
const cssString = `"(?:` + cssEscape + `|[^"\\\n\r\f])*"|'(?:` + cssEscape + `|[^'\\\n\r\f])*'`

var themeCSSTokens = regexp.MustCompile(`(?is)/\*.*?\*/|url\([ \t\n\f\r]*(?:` + cssString + `)|url\([^)]*|` + cssString + `|` + cssEscape)
var themeCSSFetch = regexp.MustCompile(`(?i)@import|image-set\(|\bsrc\(|url\(`)

func themeCSSLoadsFiles(css string) bool {
	code := themeCSSTokens.ReplaceAllStringFunc(css, func(token string) string {
		if strings.HasPrefix(token, "/*") || token[0] == '"' || token[0] == '\'' {
			return ""
		}
		if len(token) >= 4 && strings.EqualFold(token[:4], "url(") {
			address := strings.TrimLeft(token[4:], " \t\n\f\r")
			if len(address) > 0 && (address[0] == '"' || address[0] == '\'') {
				address = address[1:]
			}
			if strings.HasPrefix(address, "#") || strings.HasPrefix(strings.ToLower(address), "data:") {
				return ""
			}
			return "url("
		}
		return token
	})
	return themeCSSFetch.MatchString(code)
}
