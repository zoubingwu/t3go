package server

import (
	"regexp"
	"strconv"
	"strings"

	weburl "github.com/nationallibraryofnorway/whatwg-url/url"
)

var (
	cafePull      = regexp.MustCompile(`^/([^/]+/[^/]+)/pulls?/([0-9]+)(?:/|$)`)
	githubPull    = regexp.MustCompile(`^/([^/]+/[^/]+)/pull/([0-9]+)(?:/|$)`)
	gitlabPull    = regexp.MustCompile(`^/([^/]+(?:/[^/]+)+)/-/merge_requests/([0-9]+)(?:/|$)`)
	bitbucketPull = regexp.MustCompile(`^/([^/]+/[^/]+)/pull-requests/([0-9]+)(?:/|$)`)
	forgejoPull   = regexp.MustCompile(`^/([^/]+(?:/[^/]+)+)/pulls/([0-9]+)(?:/|$)`)
	azurePull     = regexp.MustCompile(`^/((?:[^/]+/)*_git/[^/]+)/pullrequest/([0-9]+)(?:/|$)`)
	azureSSHRepo  = regexp.MustCompile(`^(?:ssh\.dev\.azure\.com|vs-ssh\.visualstudio\.com)/v3/([^/]+)/([^/]+)/([^/]+)$`)
	azureOldRepo  = regexp.MustCompile(`^([^.]+)\.visualstudio\.com/(?:defaultcollection/)?([^/]+)/_git/([^/]+)$`)
)

type legacyPull struct {
	repository, url string
	number          float64
}

func canonicalLegacyRepo(key string) string {
	key = azureSSHRepo.ReplaceAllString(key, "dev.azure.com/$1/$2/_git/$3")
	return azureOldRepo.ReplaceAllString(key, "dev.azure.com/$1/$2/_git/$3")
}

// Only links that carried an authority or canonicalized to Azure overrode the saved repository.
func (p legacyPull) key() (string, string) {
	fallback := strings.ToLower(strings.Trim(p.repository, jsWhitespace))
	u, err := weburl.Parse(p.url)
	if err != nil || u.Hostname() == "" {
		return "unknown", fallback
	}
	host := strings.ToLower(u.Hostname())
	if u.Scheme() != "http" && u.Scheme() != "https" {
		return host, fallback
	}
	var match []string
	authority := false
	path := u.Pathname()
	hasLabel := func(apex, label string) bool {
		return host == apex || strings.HasSuffix(host, "."+apex) || strings.Contains("."+host+".", "."+label+".")
	}
	if host == "git.cafe" || host == "staging.git.cafe" {
		match = cafePull.FindStringSubmatch(path)
	} else {
		if hasLabel("github.com", "github") {
			match = githubPull.FindStringSubmatch(path)
		}
		if match == nil {
			match = forgejoPull.FindStringSubmatch(path)
			authority = match != nil
		}
		if match == nil {
			match = gitlabPull.FindStringSubmatch(path)
		}
		if match == nil && hasLabel("bitbucket.org", "bitbucket") {
			match = bitbucketPull.FindStringSubmatch(path)
		}
	}
	if match == nil {
		match = azurePull.FindStringSubmatch(u.Pathname())
		authority = u.Port() != ""
	}
	if match == nil {
		return host, fallback
	}
	n, err := strconv.ParseFloat(match[2], 64)
	if err != nil || n > 9007199254740991 || n != p.number {
		return host, fallback
	}
	repo := strings.ToLower(match[1])
	if !authority && !strings.HasPrefix(canonicalLegacyRepo(host+"/"+repo), "dev.azure.com/") {
		return host, fallback
	}
	if authority {
		host = strings.ToLower(u.Host())
	}
	h, r, _ := strings.Cut(canonicalLegacyRepo(host+"/"+repo), "/")
	return h, r
}
