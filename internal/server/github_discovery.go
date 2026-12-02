package server

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"regexp"
	"slices"
	"strings"
)

var ghTokenSource = regexp.MustCompile("^(?:GH|GITHUB)_(?:ENTERPRISE_)?TOKEN$")
var ghTokenLine = regexp.MustCompile("(?i)^[-\\s]*token(?:\\s+scopes?)?:")

// The JSON object order is significant when gh knows accounts on several hosts.
func discoveryAccounts(stdout string) ([]object, bool) {
	dec := json.NewDecoder(bytes.NewReader(rawObjectField([]byte(stdout), "hosts")))
	if start, err := dec.Token(); err != nil || start != json.Delim('{') {
		return nil, false
	}
	accounts := []object{}
	for dec.More() {
		if _, err := dec.Token(); err != nil {
			return nil, false
		}
		var rows []object
		if dec.Decode(&rows) != nil || rows == nil {
			return nil, false
		}
		for _, row := range rows {
			host, h := row["host"].(string)
			login, l := row["login"].(string)
			state, s := row["state"].(string)
			active, a := row["active"].(bool)
			if !h || !l || !s || !a || !mcpOptionalFields[string](row, "error", "tokenSource") {
				return nil, false
			}
			host = strings.ToLower(strings.TrimSpace(host))
			login = strings.TrimSpace(login)
			if host == "" || login == "" {
				continue
			}
			entry := object{"account": login, "host": host, "active": active, "authenticated": state == "success"}
			if detail := strings.TrimSpace(str(row, "error")); detail != "" {
				entry["error"] = detail
			}
			if source := str(row, "tokenSource"); ghTokenSource.MatchString(source) {
				entry["environmentVariable"] = source
			}
			accounts = append(accounts, entry)
		}
	}
	return accounts, true
}

func githubAccountDetail(variable string) string {
	return "Using " + variable + " from the server environment; it overrides the account chosen in Settings."
}

func githubCLIAuth(res discoveryOutput, hosts object) object {
	if res.detail != "" {
		return discoveryAuth("unknown", "", "", res.detail)
	}
	accounts, ok := discoveryAccounts(res.stdout)
	if !ok {
		output := res.stdout + "\n" + res.stderr
		if res.exit != 0 && strings.Contains(output, "unknown flag: --json") {
			return discoveryAuth("unknown", "", "", "GitHub CLI is too old to report sign-in status. Update `gh` to 2.81.0 or newer (for example `brew upgrade gh`) and rescan.")
		}
		status, detail := "unknown", "GitHub CLI auth status could not be parsed."
		if res.exit != 0 {
			status, detail = "unauthenticated", "Run `gh auth login` to authenticate GitHub CLI."
		}
		for line := range strings.SplitSeq(output, "\n") {
			if line = strings.TrimSpace(line); line != "" && !ghTokenLine.MatchString(line) {
				detail = line
				break
			}
		}
		return discoveryAuth(status, "", "", detail)
	}
	result := githubSelectedAccount(accounts, hosts)
	result["accounts"] = accounts
	return result
}

func githubSelectedAccount(accounts []object, hosts object) object {
	var fallback, failed object
	var order []string
	for _, row := range accounts {
		host := str(row, "host")
		if !slices.Contains(order, host) {
			order = append(order, host)
		}
		if failed == nil || (failed["active"] != true && row["active"] == true) {
			failed = row
		}
		if row["authenticated"] == true && (fallback == nil || (fallback["active"] != true && row["active"] == true)) {
			fallback = row
		}
	}
	if fallback == nil {
		detail := str(failed, "error")
		if detail == "" {
			detail = "Run `gh auth login` to authenticate GitHub CLI with an active account."
		}
		return discoveryAuth("unauthenticated", "", str(failed, "host"), detail)
	}
	first := str(fallback, "host")
	order = slices.DeleteFunc(order, func(s string) bool { return s == first })
	for _, host := range append([]string{first}, order...) {
		choice := asObject(githubHostValue(hosts, host))
		if choice["enabled"] == false {
			continue
		}
		var chosen object
		best := 0
		for _, row := range accounts {
			if row["host"] != host || row["authenticated"] != true {
				continue
			}
			rank := 1
			switch {
			case row["environmentVariable"] != nil:
				rank = 4
			case row["account"] == choice["account"]:
				rank = 3
			case row["active"] == true:
				rank = 2
			}
			if rank > best {
				best, chosen = rank, row
			}
		}
		if chosen != nil {
			detail := ""
			if variable := str(chosen, "environmentVariable"); variable != "" {
				detail = githubAccountDetail(variable)
			}
			return discoveryAuth("authenticated", str(chosen, "account"), host, detail)
		}
	}
	return discoveryAuth("unauthenticated", "", first, "Every GitHub host gh is signed in to is turned off in Settings → Source control & issues.")
}

func (s *Server) discoverGitHub(ctx context.Context, item object) {
	s.hostFiles.RLock()
	raw, _ := readSettingsData(s.settingsPath())
	hosts := asObject(githubHostSettings(raw)["hosts"])
	s.hostFiles.RUnlock()
	auth := discoveryAuth("unknown", "", "", str(item, "installHint"))
	if item["status"] == "available" {
		auth = githubCLIAuth(s.runDiscoveryProbe(ctx, "gh", "auth", "auth", "status", "--json", "hosts"), hosts)
	}
	item["auth"] = auth
	if s.githubAppClientID != "" {
		item["appSignIn"] = true
	}
	const host = "github.com"
	token, _, failure := s.githubSettingsCredential(ctx, host)
	if failure != nil {
		if failure.cause["name"] == "SettingsSecretUnresolvedError" {
			item["status"] = "available"
			item["auth"] = discoveryAuth("unauthenticated", "", host, failure.detail)
		}
		return
	}
	source := "the token saved in Settings"
	accepted := "Using the token saved in Settings; it overrides GH_TOKEN and the gh login."
	refused := "GitHub refused the token saved in Settings. Replace or remove it in Settings → Source control & issues."
	signedIn := token == "" && s.githubAppClientID != "" && strings.TrimSpace(s.readAppSession()) != ""
	if signedIn {
		source = "the " + githubAppName + " sign-in"
		accepted = "Signed in with " + githubAppName + "."
		refused = "GitHub refused the " + githubAppName + " sign-in. Sign in again in Settings → Source control & issues."
		token, failure = s.githubToken(ctx, host)
	} else if token == "" {
		for _, key := range []string{"GH_TOKEN", "GITHUB_TOKEN"} {
			if token = strings.TrimSpace(os.Getenv(key)); token != "" {
				source = "the token in " + key
				accepted = githubAccountDetail(key)
				refused = "GitHub refused " + source + ". Replace it, or unset it to use `gh auth login`."
				break
			}
		}
	}
	if (token == "" && failure == nil) || ctx.Err() != nil {
		return
	}
	var viewer any
	if failure == nil {
		viewer, failure = s.githubSend(ctx, host, token, "/user", nil, githubHTTPOptions{quota: githubQuotaOrdinary})
	}
	result := discoveryAuth("unauthenticated", "", host, refused)
	if login, ok := asObject(viewer)["login"].(string); ok {
		result = discoveryAuth("authenticated", login, host, accepted)
	} else if failure != nil && failure.cause["name"] != "GitHubApiAuthenticationError" && failure.cause["_id"] != "Cause" {
		result = discoveryAuth("unknown", "", host, "Could not check "+source+": "+str(failure.cause, "message"))
	}
	if accounts, ok := auth["accounts"]; ok {
		result["accounts"] = accounts
	}
	item["status"], item["auth"] = "available", result
}
