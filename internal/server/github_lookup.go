package server

import (
	"context"
	"os"
	"strings"
)

func (s *Server) lookupRepository(ctx context.Context, input object) (object, error) {
	kind := str(input, "provider")
	if kind != "github" {
		failure := object{"_tag": "SourceControlRepositoryError", "provider": kind, "operation": "lookupRepository"}
		switch kind {
		case "unknown":
			failure["detail"] = "Choose a source control provider before continuing."
		case "gitlab", "forgejo", "bitbucket", "azure-devops", "gitcafe", "cursor-origin", "tanstack-source":
			failure["detail"] = "This t3go release supports repository lookup on GitHub only."
		default:
			failure["detail"] = "The source control operation could not be completed."
			failure["cause"] = namedCause("SourceControlProviderError", "Source control provider "+kind+" failed in getRepositoryCloneUrls: No "+kind+" source control provider is registered.", nil)
		}
		return nil, &rpcFailure{failure}
	}
	cwd := rawString(input, "cwd")
	if cwd == "" {
		cwd = s.Cwd
	}
	host := githubLookupHost(ctx, cwd)
	name := strings.Trim(str(input, "repository"), jsWhitespace)
	r, ok := githubSelector(name, host)
	if !ok {
		if strings.HasSuffix(strings.ToLower(name), ".git") {
			name = name[:len(name)-4]
		}
		if name == "" || strings.ContainsAny(name, "/"+jsWhitespace) {
			return nil, repositoryLookupFailure(&githubFailure{"Repositories are named owner/name.", namedCause("GitHubRepositoryLookupError", "", nil)})
		}
		owner, e := s.githubViewerLogin(ctx, host)
		if e != nil {
			return nil, repositoryLookupFailure(e)
		}
		r = githubRepository{host, owner, name}
	}
	repo, e := s.githubRepositoryCloneInfo(ctx, r)
	if e != nil {
		return nil, repositoryLookupFailure(e)
	}
	return object{"provider": kind, "nameWithOwner": repo["full_name"], "url": repo["html_url"], "sshUrl": repo["ssh_url"]}, nil
}

func repositoryLookupFailure(e *githubFailure) error {
	detail := "The source control operation could not be completed."
	if str(e.cause, "name") == "GitHubRepositoryLookupError" {
		detail = e.detail
	}
	cause := namedCause("SourceControlProviderError", "Source control provider github failed in getRepositoryCloneUrls: "+e.detail, e.cause)
	return &rpcFailure{object{"_tag": "SourceControlRepositoryError", "provider": "github", "operation": "lookupRepository", "detail": detail, "cause": cause}}
}

func (s *Server) githubRepositoryCloneInfo(ctx context.Context, r githubRepository) (object, *githubFailure) {
	repo, e := s.githubCheckoutRepository(ctx, r)
	if e != nil && str(e.cause, "name") == "GitHubApiNotFoundError" {
		detail := "Repository " + r.owner + "/" + r.name + " was not found. Check the owner and name and try again."
		return nil, &githubFailure{detail, namedCause("GitHubRepositoryLookupError", "", e.cause)}
	}
	return repo, e
}

func (s *Server) githubViewerLogin(ctx context.Context, host string) (string, *githubFailure) {
	token, e := s.githubToken(ctx, host)
	if e != nil {
		return "", e
	}
	v, e := s.githubRequest(ctx, host, token, "/user", nil)
	if e != nil {
		if e.detail == "GitHub returned an invalid change request list." {
			return "", &githubFailure{"GitHub request failed.", e.cause}
		}
		return "", e
	}
	shape := storageContracts.Roots["GitHubViewerLogin"]
	viewer, ok := decodeStoredShape(shape, v, "")
	if !ok {
		return "", &githubFailure{"GitHub request failed.", githubRestDecode(forgeRecordError(shape, v, "")).cause}
	}
	return str(asObject(viewer), "login"), nil
}

// With no bound repository, a recognized origin supplies the preferred API host.
func githubLookupHost(ctx context.Context, cwd string) string {
	fallback, ok := os.LookupEnv("GH_HOST")
	if !ok {
		fallback = "github.com"
	}
	fallback = strings.ToLower(fallback)
	if r, ok := githubSelector(os.Getenv("GH_REPO"), fallback); ok {
		return r.host
	}
	host := ""
	available := map[string]bool{}
	for line := range strings.SplitSeq(gitRead(ctx, cwd, "remote", "-v"), "\n") {
		m := fetchRemoteLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		raw, scheme := gitRemoteHost(m[2])
		isSSH := scheme == "ssh" || !strings.Contains(m[2], "://")
		recognized := str(recognizeGitRemote(m[2]), "kind") == "github"
		if isSSH && (githubSSHOrg.MatchString(raw) || !strings.Contains(raw, ".") && strings.Contains(raw, "github")) {
			raw = "github.com"
			recognized = true
		}
		if recognized && (host == "" || m[1] == "origin") {
			host = raw
		}
		if r, valid := githubRemote(m[2]); valid {
			available[r.host] = true
		}
	}
	if available[host] {
		return host
	}
	return fallback
}
