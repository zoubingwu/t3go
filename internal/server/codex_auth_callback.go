package server

import (
	_ "embed"
	"html"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"text/template"
)

//go:embed codex_auth_callback.html
var chatCallbackHTML string
var chatPage = template.Must(template.New("callback").Parse(chatCallbackHTML))
var welcomeAgent = regexp.MustCompile(`^agents:[\w-]+$`)

func chatReturnURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil {
		return ""
	}
	desktop := (u.Scheme == "t3code" || u.Scheme == "t3code-dev") && u.Host == "app"
	web := (u.Scheme == "http" || u.Scheme == "https") && (u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback() || u.Scheme == "https" && u.Host == "app.t3.codes")
	if !desktop && !web || u.Path != "/welcome" && u.Path != "/settings" && !strings.HasPrefix(u.Path, "/settings/") {
		return ""
	}
	q := u.Query()
	for k := range q {
		if u.Path == "/welcome" || !slices.Contains([]string{"machine", "project", "checkout", "environmentId", "instanceId"}, k) {
			q.Del(k)
		}
	}
	u.RawQuery = q.Encode()
	if u.Path != "/welcome" || !welcomeAgent.MatchString(u.Fragment) {
		u.Fragment = ""
	}
	return u.String()
}

func chatCallbackPage(w http.ResponseWriter, success bool, raw string) {
	nonce := chatRandom(24)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'nonce-"+nonce+"'; base-uri 'none'; frame-ancestors 'none'")
	destination := chatReturnURL(raw)
	title, description := "Sign-in couldn&#39;t finish", "Return to T3 Code and try signing in again."
	if success {
		title, description = "You&#39;re signed in", "Return to T3 Code to continue. You can close this tab."
		if destination != "" {
			description = "Returning to T3 Code. You're ready to continue."
		}
	}
	_ = chatPage.Execute(w, object{"Success": success, "Nonce": nonce, "Title": title, "Description": description, "Destination": html.EscapeString(destination)})
}
