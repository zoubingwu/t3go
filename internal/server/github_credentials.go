package server

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"time"
)

func githubCLI(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "gh", args...)
	cmd.Env = append(os.Environ(), "GH_DEBUG=", "GH_PROMPT_DISABLED=1", "GH_ENTERPRISE_TOKEN=", "GITHUB_ENTERPRISE_TOKEN=")
	isolateWorktreeProcess(cmd)
	out := cappedOutput{limit: 1_000_000}
	cmd.Stdout = &out
	err := cmd.Run()
	return strings.TrimSpace(out.b.String()), err
}
func githubEnvToken(host string) string {
	var names []string
	switch {
	case host == "github.com" || strings.HasSuffix(host, ".ghe.com"):
		names = []string{"GH_TOKEN", "GITHUB_TOKEN"}
	case strings.EqualFold(strings.TrimSpace(os.Getenv("GH_HOST")), host):
		names = []string{"GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"}
	}
	for _, k := range names {
		if t := strings.TrimSpace(os.Getenv(k)); t != "" {
			return t
		}
	}
	return ""
}
func githubMissingLogin(host string) *githubFailure {
	return githubError("GitHubNotSignedInError", "No GitHub credential for "+host+": run `gh auth login --hostname "+host+"`.")
}
func githubHostValue(m object, host string) any {
	if v, ok := m[host]; ok {
		return v
	}
	for key, v := range m {
		if strings.EqualFold(strings.TrimSpace(key), host) {
			return v
		}
	}
	return nil
}

// The upstream settings file holds a marker for values saved in the local secret store.
func (s *Server) githubStoredToken(host, value string) string {
	if value == secretMarker {
		b, err := s.readSlot(githubTokenSlot(host))
		if err != nil {
			return ""
		}
		value = string(b)
	}
	return strings.TrimSpace(value)
}

func (s *Server) githubSettingsCredential(ctx context.Context, host string) (string, string, *githubFailure) {
	s.hostFiles.RLock()
	raw, _ := readSettingsData(s.settingsPath())
	settings := githubHostSettings(raw)
	choice := asObject(githubHostValue(asObject(settings["hosts"]), host))
	if choice["enabled"] == false {
		s.hostFiles.RUnlock()
		return "", "", githubError("GitHubHostDisabledError", "GitHub host "+host+" is turned off in Settings → Source control & issues.")
	}
	saved := githubHostValue(asObject(settings["tokens"]), host)
	if ref := asObject(saved); ref != nil {
		s.hostFiles.RUnlock()
		providers := asObject(raw["secretProviders"])
		if token := strings.TrimSpace(s.secrets.read(ctx, providers, ref, false)); token != "" {
			return token, "", nil
		}
		return "", "", githubError("SettingsSecretUnresolvedError", `Could not read the credential from the secret provider "`+secretLabel(providers, ref)+`". Unlock or fix it in Settings, then try again.`)
	}
	defer s.hostFiles.RUnlock()
	if t, ok := saved.(string); ok {
		if token := s.githubStoredToken(host, t); token != "" {
			return token, "", nil
		}
	}
	return "", str(choice, "account"), nil
}

func (s *Server) githubToken(ctx context.Context, host string) (string, *githubFailure) {
	token, _, failure := s.githubSelectedToken(ctx, host)
	return token, failure
}

func (s *Server) githubSelectedToken(ctx context.Context, host string) (string, bool, *githubFailure) {
	if !githubHostname.MatchString(host) {
		return "", false, githubMissingLogin(host)
	}
	token, account, failure := s.githubSettingsCredential(ctx, host)
	if failure != nil || token != "" {
		return token, false, failure
	}
	app, appFailure := s.githubAppToken(ctx, host)
	if app != "" {
		return app, true, nil
	}
	personal, personalFailure := s.githubPersonalToken(ctx, host, account)
	if personalFailure != nil && appFailure != nil {
		return "", false, appFailure
	}
	return personal, false, personalFailure
}

func (s *Server) githubPersonalToken(ctx context.Context, host, account string) (string, *githubFailure) {
	if t := githubEnvToken(host); t != "" {
		return t, nil
	}
	key := host + "\x00" + account
	g := &s.github
	for {
		g.mu.Lock()
		if cached := g.credentials[key]; time.Now().Before(cached.expires) {
			g.mu.Unlock()
			return cached.token, cached.failure
		}
		if ready := g.loading[key]; ready != nil {
			g.mu.Unlock()
			select {
			case <-ready:
				continue
			case <-ctx.Done():
				return "", githubMissingLogin(host)
			}
		}
		if g.loading == nil {
			g.loading = map[string]chan struct{}{}
		}
		ready := make(chan struct{})
		g.loading[key] = ready
		g.mu.Unlock()
		defer func() { g.mu.Lock(); delete(g.loading, key); close(ready); g.mu.Unlock() }()
		break
	}
	result := githubCLICredential(ctx, host, account)
	if result.failure != nil && (result.failure.cause["name"] == "GitHubCliTimeoutError" || result.failure.cause["name"] == "GitHubCliFailedError") {
		return "", result.failure
	}
	ttl := 5 * time.Minute
	if result.failure != nil {
		ttl = 10 * time.Second
	}
	result.expires = time.Now().Add(ttl)
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.credentials == nil {
		g.credentials = map[string]githubCredential{}
	}
	if len(g.credentials) >= 32 {
		var old string
		var when time.Time
		for k, v := range g.credentials {
			if when.IsZero() || v.expires.Before(when) {
				old, when = k, v.expires
			}
		}
		delete(g.credentials, old)
	}
	g.credentials[key] = result
	return result.token, result.failure
}

func githubCLICredential(ctx context.Context, host, account string) githubCredential {
	var result githubCredential
	for {
		args := []string{"auth", "token", "--hostname", host}
		if account != "" {
			args = append(args, "--user", account)
		}
		limited, cancel := context.WithTimeout(ctx, 10*time.Second)
		token, err := githubCLI(limited, args...)
		timedOut := limited.Err() != nil
		cancel()
		var exit *exec.ExitError
		switch {
		case timedOut:
			failure := githubError("GitHubCliTimeoutError", "The GitHub CLI did not hand over a credential for "+host+" within 10 seconds. The server may be overloaded; try again.")
			cwd, _ := os.Getwd()
			failure.cause["cause"] = namedCause("VcsProcessTimeoutError", "VCS process timed out in GitHubCredentials.get: gh ("+cwd+") after 10000ms", nil)
			return githubCredential{failure: failure}
		case errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist):
			result.failure = githubError("GitHubCliMissingError", "No GitHub credential for "+host+": set GH_TOKEN, or install the GitHub CLI and run `gh auth login`.")
			result.failure.detail = "No GitHub credential on the server. Set GH_TOKEN, or install the GitHub CLI and run `gh auth login`."
		case errors.As(err, &exit) || (err == nil && token == ""):
			if account != "" {
				account = ""
				continue
			}
			result.failure = githubMissingLogin(host)
		case err != nil:
			return githubCredential{failure: githubError("GitHubCliFailedError", "The GitHub CLI could not hand over a credential for "+host+". Check `gh auth status` on the server.")}
		default:
			result.token = token
		}
		break
	}
	return result
}
