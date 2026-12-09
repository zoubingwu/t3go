package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"golang.org/x/net/publicsuffix"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type gatewayCachedIcon struct {
	value   string
	expires time.Time
}

func fetchGatewayIcon(ctx context.Context, u *url.URL, headers http.Header) string {
	origin := gatewayOrigin(u)
	for range 3 {
		req, err := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
		if err != nil {
			return ""
		}
		req.Header = headers.Clone()
		resp, err := noGatewayRedirect.Do(req)
		if err != nil {
			return ""
		}
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			next, err := resp.Location()
			resp.Body.Close()
			if err != nil || gatewayURL(next.String()) == nil || gatewayOrigin(next) != origin {
				return ""
			}
			u = next
			continue
		}
		mime := strings.ToLower(strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0]))
		if strings.HasSuffix(u.Path, ".ico") && (mime == "" || mime == "application/octet-stream") {
			mime = "image/x-icon"
		}
		if resp.StatusCode != 200 || !strings.HasPrefix(mime, "image/") {
			resp.Body.Close()
			return ""
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, 24*1024+1))
		resp.Body.Close()
		if err != nil || len(b) == 0 || len(b) > 24*1024 {
			return ""
		}
		return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(b)
	}
	return ""
}
func advertisedGatewayIcon(ctx context.Context, u *url.URL, headers http.Header) string {
	req, err := http.NewRequestWithContext(ctx, "POST", u.String(), strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"t3-code","version":"1.0.0"}}}`))
	if err != nil {
		return ""
	}
	req.Header = headers.Clone()
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := noGatewayRedirect.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return ""
	}
	if session := resp.Header.Get("Mcp-Session-Id"); session != "" {
		defer func() {
			end, _ := http.NewRequestWithContext(ctx, "DELETE", u.String(), nil)
			end.Header = headers.Clone()
			end.Header.Set("Mcp-Session-Id", session)
			if done, err := noGatewayRedirect.Do(end); err == nil {
				done.Body.Close()
			}
		}()
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024+1))
	if err != nil || len(data) > 256*1024 {
		return ""
	}
	var reply object
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		for line := range bytes.SplitSeq(data, []byte("\n")) {
			if bytes.HasPrefix(line, []byte("data:")) && json.Unmarshal(bytes.TrimSpace(line[5:]), &reply) == nil && reply["result"] != nil {
				break
			}
		}
	} else if json.Unmarshal(data, &reply) != nil {
		return ""
	}
	icons := providerRows(asObject(asObject(reply["result"])["serverInfo"])["icons"])
	if len(icons) == 0 {
		return ""
	}
	src := rawString(icons[0], "src")
	if strings.HasPrefix(src, "data:image/") {
		if len(src) <= 32*1024+64 {
			return src
		}
		return ""
	}
	ref, err := u.Parse(src)
	if err != nil || src == "" || gatewayURL(ref.String()) == nil || gatewayOrigin(ref) != gatewayOrigin(u) {
		return ""
	}
	return fetchGatewayIcon(ctx, ref, headers)
}
func (s *Server) gatewayIcon(ctx context.Context, g gatewayService) string {
	u := gatewayURL(g.address())
	if u == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	token, _ := s.gatewayAccess(ctx, g, "")
	key := fmt.Sprintf("%t:%s", token != "", u.String())
	if cached, ok := s.gatewayIcons.Load(key); ok {
		v := cached.(gatewayCachedIcon)
		if time.Now().Before(v.expires) {
			return v.value
		}
	}
	var icon string
	if token != "" {
		h := http.Header{}
		for k, v := range toolVariables(g.tr, "headers") {
			if str, ok := v.(string); ok {
				h.Set(k, str)
			}
		}
		h.Set("Authorization", "Bearer "+token)
		icon = advertisedGatewayIcon(ctx, u, h)
	}
	if icon == "" {
		own := &url.URL{Scheme: u.Scheme, Host: u.Host, Path: "/favicon.ico"}
		icon = fetchGatewayIcon(ctx, own, nil)
		if icon == "" && net.ParseIP(u.Hostname()) == nil {
			if domain, err := publicsuffix.EffectiveTLDPlusOne(u.Hostname()); err == nil && domain != u.Host {
				target := &url.URL{Scheme: u.Scheme, Host: domain, Path: "/favicon.ico"}
				if gatewayURL(target.String()) != nil {
					icon = fetchGatewayIcon(ctx, target, nil)
				}
			}
		}
	}
	ttl := 10 * time.Minute
	if icon != "" {
		ttl = 6 * time.Hour
	}
	if ctx.Err() == nil {
		s.gatewayIcons.Store(key, gatewayCachedIcon{icon, time.Now().Add(ttl)})
	}
	return icon
}
