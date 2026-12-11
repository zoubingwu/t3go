package server

import (
	"net/http"
	"os"
	"strings"

	weburl "github.com/nationallibraryofnorway/whatwg-url/url"
)

func trustedBrowserOrigins(devURL string) map[string]bool {
	origins := map[string]bool{"t3code://app": true, "t3code-dev://app": true}
	if u, err := weburl.Parse(devURL); err == nil && u.Host() != "" {
		origins[u.Protocol()+"//"+u.Host()] = true
	}
	for entry := range strings.SplitSeq(os.Getenv("T3CODE_DEV_ALLOWED_ORIGINS"), ",") {
		if origin := strings.TrimSpace(entry); origin != "" {
			origins[origin] = true
		}
	}
	return origins
}

// browserCORS handles preflight and sets response headers for ordinary HTTP requests.
func (s *Server) browserCORS(w http.ResponseWriter, r *http.Request) bool {
	h := w.Header()
	if s.DevURL != "" {
		h.Add("Vary", "Origin")
	}
	origin := r.Header.Get("Origin")
	if s.DevURL == "" || r.Header.Values("Origin") == nil {
		h.Set("Access-Control-Allow-Origin", "*")
	} else {
		h.Set("Access-Control-Allow-Credentials", "true")
		if s.browserOrigins[origin] {
			h.Set("Access-Control-Allow-Origin", origin)
		}
	}
	if r.Method != http.MethodOptions {
		return false
	}
	h.Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	h.Set("Access-Control-Allow-Headers", "authorization,b3,traceparent,content-type,content-encoding,dpop,if-none-match,if-modified-since,x-t3-orchestration-protocol")
	h.Set("Access-Control-Max-Age", "600")
	w.WriteHeader(http.StatusNoContent)
	return true
}

func (s *Server) cookieOriginAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if r.Header.Values("Origin") == nil || r.Header.Get("Sec-Fetch-Site") == "same-origin" || s.browserOrigins[origin] {
		return true
	}
	u, err := weburl.Parse(origin)
	if err != nil || u.Host() == "" {
		return false
	}
	forwarded, _, _ := strings.Cut(r.Header.Get("X-Forwarded-Host"), ",")
	return strings.EqualFold(u.Host(), r.Host) || strings.EqualFold(u.Host(), strings.TrimSpace(forwarded))
}
