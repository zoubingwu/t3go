package server

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	weburl "github.com/nationallibraryofnorway/whatwg-url/url"
)

var numberedPullRequest = regexp.MustCompile("^#([0-9]+)$")
var fetchRemoteLine = regexp.MustCompile(`^(\S+)\t(.+) \(fetch\)(?:\s+\[[^\]]+\])?$`)

type detectedForge struct {
	kind, remote string
	expires      time.Time
}

func safeForgeReference(ref string) string {
	parts := strings.FieldsFunc(ref, func(r rune) bool {
		return r < 32 || r == 127 || strings.ContainsRune(jsWhitespace, r)
	})
	value := strings.Join(parts, " ")
	if u, err := weburl.Parse(value); err == nil {
		u.SetUsername("")
		u.SetPassword("")
		u.SetSearch("")
		u.SetHash("")
		value = u.Href(false)
	}
	return utf16Prefix(value, 256)
}

func selectForge(remotes string) detectedForge {
	selected := detectedForge{kind: "unknown"}
	for line := range strings.SplitSeq(remotes, "\n") {
		m := fetchRemoteLine.FindStringSubmatch(strings.TrimSuffix(line, "\r"))
		if m == nil {
			continue
		}
		provider := recognizeGitRemote(m[2])
		if provider == nil {
			continue
		}
		kind := rawString(provider, "kind")
		if m[1] == "origin" {
			return detectedForge{kind: kind, remote: m[2]}
		}
		if selected.remote == "" || (selected.kind == "unknown" && kind != "unknown") {
			selected = detectedForge{kind: kind, remote: m[2]}
		}
	}
	return selected
}

func (s *Server) pullRequestForge(ctx context.Context, cwd string) (detectedForge, error) {
	s.mu.Lock()
	cached := s.forges[cwd]
	s.mu.Unlock()
	if time.Now().Before(cached.expires) {
		return cached, nil
	}
	out := gitExec(ctx, cwd, 5*time.Second, gitOptions{limit: 64 << 10}, "remote", "-v")
	if out.code != 0 {
		return detectedForge{}, &rpcFailure{object{"_tag": "SourceControlProviderError", "provider": "unknown", "operation": "detectProvider", "cwd": cwd, "detail": "Failed to detect source control provider.", "cause": namedCause("VcsProcessExitError", fmt.Sprintf("VCS process failed in GitVcsDriver.listRemotes: git remote -v (%s) exited with %d - %s", cwd, out.code, strings.TrimSpace(out.stderr)), nil)}}
	}
	forge := selectForge(out.stdout)
	forge.expires = time.Now().Add(5 * time.Second)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.forges == nil {
		s.forges = make(map[string]detectedForge)
	}
	if len(s.forges) >= 2048 {
		var oldest string
		var expiry time.Time
		for k, entry := range s.forges {
			if expiry.IsZero() || entry.expires.Before(expiry) {
				oldest, expiry = k, entry.expires
			}
		}
		delete(s.forges, oldest)
	}
	s.forges[cwd] = forge
	return forge, nil
}

func (s *Server) supportedPullForge(ctx context.Context, cwd, ref string) (detectedForge, error) {
	forge, err := s.pullRequestForge(ctx, cwd)
	if err != nil || forge.kind == "github" {
		return forge, err
	}
	detail := "This t3go release supports pull requests on GitHub only."
	if forge.kind == "unknown" {
		detail = "No unknown source control provider is registered."
	}
	return forge, &rpcFailure{object{"_tag": "SourceControlProviderError", "provider": forge.kind, "operation": "getChangeRequest", "cwd": cwd, "reference": safeForgeReference(ref), "detail": detail}}
}

func (s *Server) resolvePullRequest(ctx context.Context, cwd, ref string) (object, error) {
	if gitRead(ctx, cwd, "rev-parse", "--show-toplevel") == "" {
		return nil, gitWorkflowRouteError("GitWorkflowService.resolvePullRequest", cwd)
	}
	ref = numberedPullRequest.ReplaceAllString(ref, "$1")
	forge, err := s.supportedPullForge(ctx, cwd, ref)
	if err != nil {
		return nil, err
	}
	pr, err := s.readForgePull(ctx, cwd, ref, forge)
	if err != nil {
		return nil, err
	}
	return object{"pullRequest": pr.summary}, nil
}

func gitWorkflowRouteError(op, cwd string) error {
	return &rpcFailure{object{"_tag": "GitManagerError", "operation": op, "cwd": cwd, "detail": "Failed to resolve the VCS driver for this Git workflow.", "cause": namedCause("VcsUnsupportedOperationError", "VCS operation is unsupported for unknown in VcsDriverRegistry.resolve: No supported VCS repository was detected at "+cwd+".", nil)}}
}

type forgePull struct {
	summary                            object
	sha, sourceProject, owner, updated string
	draft                              bool
	cross, crossSpecified              bool
}

func githubProviderError(cwd, ref, operation string, failure *githubFailure) error {
	fields := object{"_tag": "SourceControlProviderError", "provider": "github", "operation": operation, "cwd": cwd, "reference": safeForgeReference(ref), "detail": failure.detail}
	if failure.cause != nil {
		fields["cause"] = failure.cause
	}
	return &rpcFailure{fields}
}

func (s *Server) readForgePull(ctx context.Context, cwd, ref string, forge detectedForge) (*forgePull, error) {
	if forge.kind == "github" {
		pr, err := s.githubPullRequest(ctx, cwd, ref, forge.remote)
		if err != nil {
			return nil, githubProviderError(cwd, ref, "getChangeRequest", err)
		}
		return pr, nil
	}
	pr, err := readGitLabMergeRequest(ctx, cwd, ref)
	if err != nil {
		return nil, gitLabProviderError(cwd, ref, "getChangeRequest", err)
	}
	return pr, nil
}
