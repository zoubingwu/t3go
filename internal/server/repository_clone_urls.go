package server

import (
	"bytes"
	"regexp"
	"strings"
	"sync/atomic"

	weburl "github.com/nationallibraryofnorway/whatwg-url/url"
)

var (
	cloneSSH           = regexp.MustCompile(`^ssh://(?:[^/\s]*@)?(\[[^\]@/\s]+\]|[^@:/\s]+)(:\d+)?/(.+)$`)
	cloneSCP           = regexp.MustCompile(`^(?:[^@/\s]+@)?(\[[^\]@/\s]+\]|[^:/\s\[\]]+):([^/].*)$`)
	clonePathlessQuery = regexp.MustCompile(`(?i)^([a-z][a-z0-9+.-]*://[^/?#]+)\?`)
	cloneUserInfo      = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://)[^\s/?#]+@`)
	cloneQuery         = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://[^\s?]*)\?[^\s]*`)
	cloneSingleQuery   = regexp.MustCompile(`(?i)('[a-z][a-z0-9+.-]*://[^\s?]*)\?.*'([\s:]|$)`)
	cloneDoubleQuery   = regexp.MustCompile(`(?i)("[a-z][a-z0-9+.-]*://[^\s?]*)\?.*"([\s:]|$)`)
)

func redactCloneURL(raw string) string {
	u, err := weburl.Parse(raw)
	if err != nil || (u.Username() == "" && u.Password() == "" && u.Search() == "") {
		return raw
	}
	u.SetUsername("")
	u.SetPassword("")
	u.SetSearch("")
	return u.Href(false)
}

func cloneHTTPSFallback(remote string, repo object) string {
	var host, path string
	switch {
	case cloneSSH.MatchString(remote):
		m := cloneSSH.FindStringSubmatch(remote)
		if remote == str(repo, "sshUrl") {
			return str(repo, "url")
		}
		if m[2] != "" {
			return ""
		}
		host, path = m[1], strings.NewReplacer("#", "%23", "?", "%3F").Replace(m[3])
	case cloneSCP.MatchString(remote):
		m := cloneSCP.FindStringSubmatch(remote)
		if remote == str(repo, "sshUrl") {
			return str(repo, "url")
		}
		parts := strings.Split(m[2], "/")
		for i, p := range parts {
			parts[i] = githubURIComponent(p)
		}
		host, path = m[1], strings.Join(parts, "/")
	default:
		return ""
	}
	return "https://" + host + "/" + path
}

type cloneDiagnostics struct {
	onProgress func(cloneProgress)
	filter     atomic.Int32 // percent + 1, zero for unknown
	partial    []byte
	oversized  bool
	lines      []string
}

func (t *cloneDiagnostics) Write(data []byte) (int, error) {
	n := len(data)
	for len(data) > 0 {
		at := bytes.IndexAny(data, "\r\n")
		count := at
		if count < 0 {
			count = len(data)
		}
		if len(t.partial)+count > 256<<10 {
			t.oversized = true
		}
		if !t.oversized {
			t.partial = append(t.partial, data[:count]...)
		}
		if at < 0 {
			break
		}
		t.finish()
		data = data[at+1:]
	}
	return n, nil
}

func (t *cloneDiagnostics) finish() {
	line := strings.Trim(string(t.partial), jsWhitespace)
	skip := t.oversized || line == ""
	t.partial = t.partial[:0]
	t.oversized = false
	if skip {
		return
	}
	if strings.HasPrefix(line, "Cloning into") {
		return
	}
	if p, ok := parseCloneProgress(line); ok {
		if t.onProgress != nil {
			if strings.HasPrefix(line, "Filtering content") {
				t.filter.Store(0)
				if n, ok := p.percent.(int); ok {
					t.filter.Store(int32(n + 1))
				}
			}
			t.onProgress(p)
		}
		return
	}
	line = cloneSingleQuery.ReplaceAllString(line, "${1}'${2}")
	line = cloneDoubleQuery.ReplaceAllString(line, "${1}\"${2}")
	line = cloneQuery.ReplaceAllString(line, "${1}")
	line = cloneUserInfo.ReplaceAllString(line, "${1}")
	if len(t.lines) == 4 {
		t.lines = t.lines[1:]
	}
	t.lines = append(t.lines, line)
}
