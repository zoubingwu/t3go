package server

import (
	"context"
	"strings"
)

// The driver uses encodeURIComponent separately on owner and repository.
func starSegment(s string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("-_.!~*'()", c) >= 0 {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hex[c>>4])
		b.WriteByte(hex[c&15])
	}
	return b.String()
}

func (s *Server) githubStar(ctx context.Context, host, repository string, write bool) bool {
	owner, name, ok := strings.Cut(repository, "/")
	if !ok || strings.Contains(name, "/") || owner == "" || name == "" || owner == "." || owner == ".." || name == "." || name == ".." {
		return false
	}
	token, app, failure := s.githubSelectedToken(ctx, host)
	if failure != nil {
		return false
	}
	method := "GET"
	if write {
		method = "PUT"
	}
	path := "/user/starred/" + starSegment(owner) + "/" + starSegment(name)
	var status int
	opts := githubHTTPOptions{method: method, status: &status, statusOnly: true, quota: githubQuotaOrdinary}
	_, failure = s.githubSend(ctx, host, token, path, nil, opts)
	if app && failure != nil && (status == 404 || status == 403 && failure.cause["name"] == "GitHubApiResponseError" && strings.Contains(strings.ToLower(failure.detail), "not accessible by integration")) {
		personal, account, err := s.githubSettingsCredential(ctx, host)
		if err == nil && personal == "" {
			personal, err = s.githubPersonalToken(ctx, host, account)
		}
		if err == nil {
			_, failure = s.githubSend(ctx, host, personal, path, nil, opts)
		}
	}
	return failure == nil && status == 204
}

func (s *Server) sourceControlAccount(ctx context.Context, method string, p object) any {
	host := strings.ToLower(str(p, "host"))
	repo := str(p, "repository")
	if method == "sourceControl.appAccess" {
		state := "signed-out"
		if p["provider"] == "github" {
			state = s.githubCoverageFor(ctx, host).reach(repo)
		}
		return object{"status": state}
	}
	return p["provider"] == "github" && s.githubStar(ctx, host, repo, method == "sourceControl.star")
}
