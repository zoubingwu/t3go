package server

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
)

func requestClient(r *http.Request) cliClient {
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	ip = strings.TrimPrefix(ip, "::ffff:")
	if addr, err := netip.ParseAddr(ip); err == nil && addr.IsLoopback() {
		forwarded := r.Header.Values("X-Forwarded-For")
		if len(forwarded) > 0 {
			chain := strings.Split(forwarded[len(forwarded)-1], ",")
			candidate := strings.TrimPrefix(strings.Trim(chain[len(chain)-1], jsWhitespace), "::ffff:")
			if _, err := netip.ParseAddr(candidate); err == nil {
				ip = candidate
			}
		}
	}
	ua := strings.Trim(r.UserAgent(), jsWhitespace)
	lower := strings.ToLower(ua)
	has := func(words ...string) bool {
		for _, w := range words {
			if strings.Contains(lower, w) {
				return true
			}
		}
		return false
	}
	client := cliClient{IP: ip, UserAgent: ua, Device: "desktop"}
	switch {
	case ua == "":
		client.Device = "unknown"
	case has("bot", "crawler", "spider", "slurp", "curl", "wget"):
		client.Device = "bot"
	case has("ipad", "tablet"):
		client.Device = "tablet"
	case has("iphone", "mobile"):
		client.Device = "mobile"
	}
	switch {
	case has("edg/", "edge/", "edga/", "edgios/"):
		client.Browser = "Edge"
	case has("opr/", "opios/"):
		client.Browser = "Opera"
	case has("firefox/", "fxios/"):
		client.Browser = "Firefox"
	case has("electron/"):
		client.Browser = "Electron"
	case has("chrome/", "crios/"):
		client.Browser = "Chrome"
	case has("safari/"):
		client.Browser = "Safari"
	}
	switch {
	case has("iphone", "ipad", "ipod"):
		client.OS = "iOS"
	case has("android"):
		client.OS = "Android"
	case has("mac os x", "macintosh"):
		client.OS = "macOS"
	case has("windows nt"):
		client.OS = "Windows"
	case has("linux"):
		client.OS = "Linux"
	}
	return client
}
