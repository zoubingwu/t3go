package server

import (
	"context"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"

	weburl "github.com/nationallibraryofnorway/whatwg-url/url"
)

type githubRepository struct{ host, owner, name string }

var githubHostname = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)*(?::[0-9]{1,5})?$`)
var githubPullPath = regexp.MustCompile(`^/([^/]+)/([^/]+)/pull/([1-9][0-9]*)(?:/.*)?$`)
var githubSSHOrg = regexp.MustCompile(`^github\.com-[a-z0-9_-]+$`)

func githubSelector(raw, host string) (r githubRepository, ok bool) {
	raw = strings.TrimSpace(raw)
	isURL := strings.HasPrefix(strings.ToLower(raw), "http://") || strings.HasPrefix(strings.ToLower(raw), "https://")
	if isURL {
		u, e := weburl.Parse(raw)
		if e != nil {
			return
		}
		host, raw = strings.ToLower(u.Host()), u.Pathname()
	}
	raw = strings.TrimRight(raw, "/")
	if strings.HasSuffix(strings.ToLower(raw), ".git") {
		raw = raw[:len(raw)-4]
	}
	parts := strings.FieldsFunc(raw, func(r rune) bool { return r == '/' })
	if !isURL && len(parts) == 3 {
		host, parts = strings.ToLower(parts[0]), parts[1:]
		if !githubHostname.MatchString(host) {
			return
		}
	}
	if len(parts) != 2 {
		return
	}
	return githubRepository{host, parts[0], parts[1]}, true
}

var githubURIComponentChars = strings.NewReplacer("+", "%20", "%21", "!", "%27", "'", "%28", "(", "%29", ")", "%2A", "*")

func githubURIComponent(s string) string { return githubURIComponentChars.Replace(url.QueryEscape(s)) }
func githubCanonicalSegment(s string) string {
	v, err := url.PathUnescape(s)
	lower := cases.Lower(language.Und)
	if err != nil || !utf8.ValidString(v) {
		return lower.String(s)
	}
	return strings.ToLower(githubURIComponent(lower.String(v)))
}

func githubRemote(raw string) (githubRepository, bool) {
	host, scheme := gitRemoteHost(raw)
	if host == "" {
		return githubRepository{}, false
	}
	p := raw
	if strings.Contains(raw, "://") {
		u, e := weburl.Parse(raw)
		if e != nil {
			return githubRepository{}, false
		}
		p = u.Pathname()
	} else {
		_, p, _ = strings.Cut(raw, ":")
	}
	if (scheme == "ssh" || !strings.Contains(raw, "://")) && ((!strings.Contains(host, ".") && strings.Contains(host, "github")) || githubSSHOrg.MatchString(host)) {
		host = "github.com"
	}
	p = strings.TrimSuffix(strings.ToLower(strings.Trim(p, "/")), ".git")
	parts := strings.FieldsFunc(p, func(r rune) bool { return r == '/' })
	if len(parts) != 2 {
		return githubRepository{}, false
	}
	return githubRepository{host, githubCanonicalSegment(parts[0]), githubCanonicalSegment(parts[1])}, true
}

func githubRepoForCheckout(ctx context.Context, cwd, remote string) (githubRepository, *githubFailure) {
	host, _ := gitRemoteHost(remote)
	if r, ok := githubSelector(os.Getenv("GH_REPO"), host); ok {
		return r, nil
	}
	fallback, valid := githubRemote(remote)
	if valid {
		host = fallback.host
	}
	type candidate struct {
		name string
		repo githubRepository
		rank int
	}
	var choices []candidate
	allMatch := true
	for line := range strings.SplitSeq(gitRead(ctx, cwd, "remote", "-v"), "\n") {
		m := fetchRemoteLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		r, ok := githubRemote(m[2])
		if !ok || r.host != host {
			allMatch = false
			continue
		}
		rank := map[string]int{"upstream": 3, "github": 2, "origin": 1}[strings.ToLower(m[1])]
		choices = append(choices, candidate{m[1], r, rank})
	}
	if allMatch {
		var marked []githubRepository
		for line := range strings.SplitSeq(gitRead(ctx, cwd, "config", "--get-regexp", `^remote\..*\.gh-resolved$`), "\n") {
			f := strings.Fields(line)
			if len(f) != 2 {
				continue
			}
			for _, c := range choices {
				if f[0] != "remote."+c.name+".gh-resolved" {
					continue
				}
				r := c.repo
				if f[1] != "base" {
					parts := strings.Split(strings.ToLower(f[1]), "/")
					if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
						r = githubRepository{}
					} else {
						r.owner, r.name = parts[0], parts[1]
					}
				}
				marked = append(marked, r)
			}
		}
		if len(marked) == 1 && marked[0].host != "" {
			return marked[0], nil
		}
	}
	if len(choices) > 0 {
		sort.SliceStable(choices, func(i, j int) bool { return choices[i].rank > choices[j].rank })
		return choices[0].repo, nil
	}
	if valid {
		return fallback, nil
	}
	return githubRepository{}, &githubFailure{detail: "No GitHub repository on " + host + " was found among this checkout's git remotes."}
}
