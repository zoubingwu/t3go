package server

import (
	"context"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

var scpGitHost = regexp.MustCompile(`^[a-zA-Z0-9._-]+@([^:/]+):`)
var userlessGitHost = regexp.MustCompile(`^([^@:/\\\s]{2,}):/?[^/:\s]+(?:/[^/\s]+)*/?$`)

func gitHostingProvider(ctx context.Context, cwd, branch string) object {
	name := "origin"
	if branch != "" {
		if remote := gitRead(ctx, cwd, "config", "--get", "branch."+branch+".remote"); remote != "" {
			name = remote
		}
	}
	raw := gitRead(ctx, cwd, "config", "--get", "remote."+name+".url")
	if raw == "" && name != "origin" {
		raw = gitRead(ctx, cwd, "config", "--get", "remote.origin.url")
	}
	return recognizeGitRemote(raw)
}

func gitRemoteHost(raw string) (host, scheme string) {
	raw = strings.TrimSpace(raw)
	if m := scpGitHost.FindStringSubmatch(raw); m != nil {
		host = m[1]
	} else if m := userlessGitHost.FindStringSubmatch(raw); m != nil {
		host = m[1]
	} else if u, e := url.Parse(raw); e == nil {
		scheme = u.Scheme
		host = u.Host
		if scheme == "ssh" {
			host = u.Hostname()
		}
	}
	return strings.ToLower(host), scheme
}

func recognizeGitRemote(raw string) object {
	host, scheme := gitRemoteHost(raw)
	if host == "" {
		return nil
	}
	hostname := (&url.URL{Host: host}).Hostname()
	parts := strings.Split(hostname, ".")
	kind, label, base := "unknown", host, "https://"+host
	switch {
	case hostname == "github.com":
		kind, label = "github", "GitHub"
	case strings.HasSuffix(hostname, ".ghe.com") || slices.Contains(parts, "github"):
		kind, label = "github", "GitHub Self-Hosted"
	case hostname == "gitlab.com" || hostname == "altssh.gitlab.com":
		kind, label, base = "gitlab", "GitLab", "https://gitlab.com"
	case slices.Contains(parts, "gitlab"):
		kind, label = "gitlab", "GitLab Self-Hosted"
	case hostname == "bitbucket.org" || strings.HasSuffix(hostname, ".bitbucket.org"):
		kind, label, base = "bitbucket", "Bitbucket", "https://bitbucket.org"
	case slices.Contains(parts, "bitbucket"):
		kind, label = "bitbucket", "Bitbucket Self-Hosted"
	case hostname == "codeberg.org" || slices.Contains(parts, "gitea") || slices.Contains(parts, "forgejo"):
		kind, label = "forgejo", "Forgejo"
		if scheme == "http" {
			base = "http://" + host
		}
	case hostname == "dev.azure.com" || strings.HasSuffix(hostname, ".dev.azure.com") || strings.HasSuffix(hostname, ".visualstudio.com"):
		kind, label = "azure-devops", "Azure DevOps"
	case hostname == "git.cafe" || hostname == "staging.git.cafe":
		kind, label, base = "gitcafe", "GitCafe", "https://"+hostname
	case hostname == "origin.cursor.com":
		kind, label, base = "cursor-origin", "Cursor Origin", "https://cursor.com/codebase"
	case hostname == "source.tanstack.com":
		kind, label, base = "tanstack-source", "TanStack Source", "https://source.tanstack.com"
	}
	return object{"kind": kind, "name": label, "baseUrl": base}
}
