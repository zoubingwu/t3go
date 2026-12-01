package server

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	weburl "github.com/nationallibraryofnorway/whatwg-url/url"
	"golang.org/x/text/collate"
	"golang.org/x/text/language"
)

type identityRoot struct {
	path string
	bare bool
}

func identityGit(ctx context.Context, dir string, args ...string) (string, int) {
	out := gitExec(ctx, dir, time.Minute, gitOptions{limit: 8 << 20, worktreeProcess: true}, args...)
	if out.timedOut || out.outputClipped || out.clipped {
		return "", -1
	}
	return strings.TrimSuffix(out.stdout, "\n"), out.code
}

func findIdentityRoot(ctx context.Context, dir string) identityRoot {
	if st, err := os.Stat(dir); os.IsNotExist(err) || err == nil && !st.IsDir() {
		return identityRoot{}
	}
	top, code := identityGit(ctx, dir, "rev-parse", "--show-toplevel")
	if code == 0 {
		return identityRoot{path: top}
	}
	if code < 0 {
		return identityRoot{}
	}
	for _, layout := range []struct{ dir, entry string }{{".", "HEAD"}, {".git", ".git"}} {
		if _, err := os.Lstat(filepath.Join(dir, layout.entry)); os.IsNotExist(err) {
			continue
		}
		out, code := identityGit(ctx, dir, "--git-dir="+layout.dir, "rev-parse", "--is-bare-repository", "--absolute-git-dir")
		if code < 0 {
			return identityRoot{}
		}
		if code != 0 {
			continue
		}
		if p, ok := strings.CutPrefix(out, "true\n"); ok && p != "" {
			return identityRoot{p, true}
		}
		break
	}
	return identityRoot{}
}

var identityScheme = regexp.MustCompile(`(?i)^[a-z][a-z0-9+.-]*://`)
var identitySCP = regexp.MustCompile(`(?i)^(?:[a-z0-9._-]+@)?(\[[0-9a-f:.]+\]|[^@:/\\\s\[\]]+):/?([^/\s]+(?:/[^/\s]+)+)$`)
var identitySSH = regexp.MustCompile(`^(ssh://)?(?:([a-zA-Z0-9_][a-zA-Z0-9_.-]*)@)?([a-zA-Z0-9][a-zA-Z0-9._-]*)([:/].*)$`)
var identitySSHHost = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*$`)
var identityIP = regexp.MustCompile(`^[\d.]+$`)
var identityURLPath = regexp.MustCompile(`(?i)^(?:[^@/\s]+@[^:/\s]+:|[^@:/\\\s]{2,}:|(?:ssh|https?|git)://[^/]+/)((?:[^/\s]+/)+[^/\s]+?)(?:\.git)?/?$`)
var identityURLLogin = regexp.MustCompile(`(?i)^(https?://)[^/?#]*@`)

func identityRemote(raw string) string {
	low := strings.ToLower(raw)
	if strings.HasPrefix(low, "file:") || winDrive.MatchString(raw) {
		return ""
	}
	if !identityScheme.MatchString(raw) {
		colon := strings.IndexByte(raw, ':')
		if slash := strings.IndexAny(raw, "/\\"); colon < 0 || slash >= 0 && slash < colon {
			return ""
		}
	}
	if strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://") {
		raw = identityURLLogin.ReplaceAllString(raw, "${1}")
		if prefix, query, ok := strings.Cut(raw, "?"); ok {
			if _, fragment, has := strings.Cut(query, "#"); has {
				return prefix + "#" + fragment
			}
			return prefix
		}
	}
	return raw
}

func canonicalIdentityPath(path string) string {
	parts := strings.Split(path, "/")
	for i, p := range parts {
		parts[i] = githubCanonicalSegment(p)
	}
	return strings.Join(parts, "/")
}

func identityKey(raw string) string {
	trimmed := strings.TrimSpace(strings.ToLower(raw))
	if identityScheme.MatchString(trimmed) {
		if u, err := weburl.Parse(trimmed); err == nil {
			switch u.Protocol() {
			case "ssh:", "http:", "https:", "git:":
				path := strings.TrimSuffix(strings.TrimRight(u.Pathname(), "/"), ".git")
				parts := strings.FieldsFunc(path, func(r rune) bool { return r == '/' })
				if u.Hostname() != "" && len(parts) > 1 {
					return u.Hostname() + "/" + canonicalIdentityPath(strings.Join(parts, "/"))
				}
			}
			u.SetPassword("")
			if u.Protocol() != "ssh:" {
				u.SetUsername("")
			}
			u.SetSearch("")
			u.SetHash("")
			return strings.TrimSuffix(strings.TrimRight(u.Href(false), "/"), ".git")
		}
	}
	trimmed = strings.TrimSuffix(strings.TrimRight(trimmed, "/"), ".git")
	if m := identitySCP.FindStringSubmatch(trimmed); m != nil && !winDrive.MatchString(trimmed) {
		host := m[1]
		if strings.HasPrefix(host, "[") {
			if u, e := weburl.Parse("ssh://" + host); e == nil {
				host = u.Hostname()
			}
		}
		return host + "/" + canonicalIdentityPath(m[2])
	}
	return trimmed
}

func identityPath(key, raw string) string {
	_, canonical, _ := strings.Cut(key, "/")
	if identityScheme.MatchString(raw) {
		if i := strings.IndexAny(raw, "?#"); i >= 0 {
			raw = raw[:i]
		}
	}
	m := identityURLPath.FindStringSubmatch(raw)
	if m != nil {
		for _, p := range []string{m[1], m[1] + ".git"} {
			if canonicalIdentityPath(p) == canonicalIdentityPath(canonical) {
				return p
			}
		}
	}
	return canonical
}

func resolvedIdentityURL(ctx context.Context, raw string) string {
	if identityScheme.MatchString(raw) && !strings.HasPrefix(raw, "ssh://") {
		return raw
	}
	m := identitySSH.FindStringSubmatch(raw)
	if m == nil || strings.EqualFold(m[3], "github.com") {
		return raw
	}
	dest := m[3]
	if m[2] != "" {
		dest = m[2] + "@" + dest
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ssh", "-G", dest)
	isolateWorktreeProcess(cmd)
	out := cappedOutput{limit: 64000}
	cmd.Stdout = &out
	if cmd.Run() != nil {
		return raw
	}
	for line := range strings.SplitSeq(out.b.String(), "\n") {
		host, ok := strings.CutPrefix(line, "hostname ")
		if !ok {
			continue
		}
		host = strings.ToLower(strings.TrimSpace(host))
		if !identitySSHHost.MatchString(host) || identityIP.MatchString(host) || strings.EqualFold(m[3], host) || strings.Contains(m[3], ".") && host != "github.com" {
			return raw
		}
		return m[1] + strings.TrimSuffix(dest, m[3]) + host + m[4]
	}
	return raw
}

type identityRemotes struct {
	names []string
	urls  map[string]string
	marks []string
}

func readIdentityRemotes(ctx context.Context, root identityRoot) identityRemotes {
	run := func(args ...string) string {
		if root.bare {
			args = append([]string{"--git-dir=."}, args...)
		}
		out, code := identityGit(ctx, root.path, args...)
		if code != 0 {
			return ""
		}
		return out
	}
	remoteOutput := make(chan string, 1)
	go func() { remoteOutput <- run("remote", "-v") }()
	configured := map[string]string{}
	r := identityRemotes{urls: map[string]string{}}
	for line := range strings.SplitSeq(run("config", "--get-regexp", `^remote\..*\.(url|gh-resolved)$`), "\n") {
		key, val, ok := strings.Cut(line, " ")
		name := strings.TrimPrefix(key, "remote.")
		if !ok || name == key {
			continue
		}
		switch {
		case strings.HasSuffix(name, ".url"):
			name = strings.TrimSuffix(name, ".url")
			if _, ok := configured[name]; !ok {
				configured[name] = val
			}
		case strings.HasSuffix(name, ".gh-resolved"):
			r.marks = append(r.marks, strings.TrimSuffix(name, ".gh-resolved")+" "+val)
		}
	}
	for line := range strings.SplitSeq(<-remoteOutput, "\n") {
		m := fetchRemoteLine.FindStringSubmatch(strings.TrimSuffix(line, "\r"))
		if m == nil {
			continue
		}
		raw := m[2]
		if u := configured[m[1]]; u != "" {
			if k := str(recognizeGitRemote(u), "kind"); k != "" && k != "unknown" {
				raw = u
			}
		}
		if u := identityRemote(raw); u != "" {
			if _, ok := r.urls[m[1]]; !ok {
				r.names = append(r.names, m[1])
			}
			r.urls[m[1]] = u
		}
	}
	return r
}

func (r identityRemotes) primary() string {
	var marked, mark string
	count := 0
	for _, line := range r.marks {
		parts := strings.Fields(line)
		if len(parts) == 2 && r.urls[parts[0]] != "" {
			marked, mark = parts[0], parts[1]
			count++
		}
	}
	if count == 1 {
		if mark == "base" {
			return marked
		}
		host, _ := gitRemoteHost(r.urls[marked])
		for _, name := range r.names {
			u := r.urls[name]
			h, _ := gitRemoteHost(u)
			_, path, _ := strings.Cut(identityKey(u), "/")
			if h == host && path == strings.ToLower(mark) {
				return name
			}
		}
	}
	for _, name := range []string{"upstream", "origin"} {
		if r.urls[name] != "" {
			return name
		}
	}
	if len(r.names) == 0 {
		return ""
	}
	order := collate.New(language.AmericanEnglish)
	return slices.MinFunc(r.names, order.CompareString)
}

func (s *Server) readRepositoryIdentity(ctx context.Context, root identityRoot) object {
	r := readIdentityRemotes(ctx, root)
	name := r.primary()
	if name == "" {
		return nil
	}
	raw := r.urls[name]
	key := identityKey(resolvedIdentityURL(ctx, raw))
	path := identityPath(key, raw)
	result := object{"canonicalKey": key, "rootPath": root.path, "locator": object{"source": "git-remote", "remoteName": name, "remoteUrl": raw}}
	if path != "" {
		result["displayName"] = path
		parts := strings.FieldsFunc(path, func(r rune) bool { return r == '/' })
		if len(parts) > 0 {
			result["owner"], result["name"] = parts[0], parts[len(parts)-1]
		}
	}
	if kind := str(recognizeGitRemote(raw), "kind"); kind != "" {
		if kind == "unknown" {
			host, _ := gitRemoteHost(raw)
			if repo, ok := githubRemote(raw); ok {
				host = repo.host
			}
			if _, e := s.githubToken(ctx, host); e == nil || str(e.cause, "name") == "GitHubHostDisabledError" {
				kind = "github"
			}
		}
		result["provider"] = kind
	}
	if origin := r.urls["origin"]; origin != "" && origin != raw {
		k := identityKey(resolvedIdentityURL(ctx, origin))
		if k != key {
			fork := object{"canonicalKey": k, "remoteUrl": origin}
			if d := identityPath(k, origin); d != "" {
				fork["displayName"] = d
			}
			result["origin"] = fork
		}
	}
	return result
}
