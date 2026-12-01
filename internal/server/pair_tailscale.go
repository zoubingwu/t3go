package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

var errTailscaleUnavailable = errors.New("Could not talk to Tailscale. Is tailscaled running? Try `tailscale status`.")
var deniedServe = regexp.MustCompile("(?i)permission denied|access denied|must be root|operation not permitted")

func tailscaleCmd(ctx context.Context, timeout time.Duration, args ...string) ([]byte, error) {
	deadline, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(deadline, "tailscale", args...)
	cmd.WaitDelay = 500 * time.Millisecond
	raw, err := cmd.Output()
	if err != nil && deadline.Err() != nil {
		return nil, deadline.Err()
	}
	return raw, err
}
func tailStatus(ctx context.Context) (string, bool, error) {
	raw, err := tailscaleCmd(ctx, 3500*time.Millisecond, "status", "--json")
	if err != nil {
		return "", false, errTailscaleUnavailable
	}
	var status struct {
		Self *struct {
			DNSName string
			CapMap  map[string]json.RawMessage
		}
	}
	if json.Unmarshal(raw, &status) != nil {
		return "", false, errTailscaleUnavailable
	}
	if status.Self == nil {
		return "", false, nil
	}
	_, has := status.Self.CapMap["https"]
	return strings.TrimSuffix(strings.TrimSpace(status.Self.DNSName), "."), status.Self.CapMap != nil && !has, nil
}

func pairLocalAddress(state pairState) (string, int, bool, error) {
	if state.DevURL != "" {
		u, err := url.Parse(state.DevURL)
		if err != nil || u.Scheme != "http" || u.Hostname() == "" {
			return "", 0, false, fmt.Errorf("Tailscale Serve can only proxy plain-HTTP local targets, and this dev server runs at %s. Pair without --tailscale instead.", state.DevURL)
		}
		port := 80
		if u.Port() != "" {
			port, err = strconv.Atoi(u.Port())
			if err != nil {
				return "", 0, false, err
			}
		}
		if !loopback(u.Hostname()) {
			return u.Hostname(), port, true, nil
		}
		return "127.0.0.1", port, false, nil
	}
	host := strings.Trim(state.Host, "[]")
	if host != "" && !net.ParseIP(host).IsUnspecified() {
		return host, state.Port, true, nil
	}
	return "127.0.0.1", state.Port, false, nil
}

func proxyAddress(proxy string) (string, int) {
	if _, err := strconv.ParseUint(proxy, 10, 16); err == nil {
		proxy = "127.0.0.1:" + proxy
	}
	proxy = strings.Replace(proxy, "https+insecure://", "https://", 1)
	if strings.HasPrefix(proxy, "unix:") {
		return "", 0
	}
	if !strings.Contains(proxy, "://") {
		proxy = "http://" + proxy
	}
	u, err := url.Parse(proxy)
	if err != nil || u.Host == "" {
		return "", 0
	}
	port := 80
	if u.Scheme == "https" {
		port = 443
	}
	if u.Port() != "" {
		port, err = strconv.Atoi(u.Port())
		if err != nil {
			return "", 0
		}
	}
	return strings.ToLower(u.Hostname()), port
}

func sameProxyHost(proxy, bind string) bool {
	if ip := net.ParseIP(proxy); ip != nil {
		if ip.To4() != nil && ip.IsUnspecified() {
			proxy = "127.0.0.1"
		} else if ip.IsUnspecified() {
			return bind == "127.0.0.1" || bind == "::1"
		} else {
			proxy = ip.String()
		}
		return proxy == bind
	}
	return proxy != ""
}

func serveRootAvailable(ctx context.Context, port, localPort int, localHost string) (bool, error) {
	raw, err := tailscaleCmd(ctx, 3500*time.Millisecond, "serve", "status", "--json")
	if err != nil {
		return false, errTailscaleUnavailable
	}
	if _, err := parsePolicyRoutes(raw, localHost, localPort); err != nil {
		return false, errTailscaleUnavailable
	}
	var config struct {
		TCP map[string]struct{ TCPForward *string }
		Web map[string]struct {
			Handlers map[string]struct{ Proxy *string }
		}
	}
	if json.Unmarshal(raw, &config) != nil {
		return false, errTailscaleUnavailable
	}
	occupied := config.TCP[strconv.Itoa(port)].TCPForward != nil
	var others []string
	for key, web := range config.Web {
		n, err := strconv.Atoi(key[strings.LastIndex(key, ":")+1:])
		root, present := web.Handlers["/"]
		if err != nil || n != port || !present {
			continue
		}
		if root.Proxy == nil {
			occupied = true
			continue
		}
		host, p := proxyAddress(*root.Proxy)
		if p == localPort && sameProxyHost(host, localHost) {
			return true, nil
		}
		if !loopback(host) || p == 0 {
			occupied = true
			continue
		}
		others = append(others, net.JoinHostPort(host, strconv.Itoa(p)))
	}
	if occupied {
		return false, nil
	}
	for _, addr := range others {
		d := net.Dialer{Timeout: time.Second}
		c, err := d.DialContext(ctx, "tcp", addr)
		if err == nil {
			c.Close()
			return false, nil
		}
	}
	return true, ctx.Err()
}

func tailscalePair(ctx context.Context, target pairTarget, port int) (string, []string, error) {
	name, disabled, err := tailStatus(ctx)
	if err != nil {
		return "", nil, err
	}
	if name == "" {
		return "", nil, errors.New("This machine has no MagicDNS name. Run `tailscale up` and enable MagicDNS.")
	}
	if disabled {
		return "", nil, errors.New("Tailscale Serve is not enabled on your tailnet. Enable HTTPS certificates at https://login.tailscale.com/admin/dns, then run this command again.")
	}
	origin := "https://" + name
	if port != 443 {
		origin = "https://" + net.JoinHostPort(name, strconv.Itoa(port))
	}
	conflict := fmt.Errorf("Tailscale Serve on HTTPS port %d already fronts a different T3 Code server. Pass --tailscale-serve-port to publish this one on another port.", port)
	occupied := fmt.Errorf("HTTPS port %d on the tailnet already serves something that is not a T3 Code server. Pass --tailscale-serve-port to publish this one on another port.", port)
	desc, result := probePairServer(ctx, origin)
	if result == "descriptor" {
		if desc.EnvironmentID != target.descriptor.EnvironmentID {
			return "", nil, conflict
		}
		if target.state.DevURL == "" {
			return origin, nil, nil
		}
	}
	if result == "occupied" {
		return "", nil, occupied
	}
	host, localPort, explicit, err := pairLocalAddress(target.state)
	if err != nil {
		return "", nil, err
	}
	available, err := serveRootAvailable(ctx, port, localPort, host)
	if err != nil {
		return "", nil, err
	}
	if !available {
		return "", nil, occupied
	}
	failed := fmt.Errorf("tailscale serve failed for HTTPS port %d. Run `tailscale serve --https=%d --bg <local-url>` by hand to see why.", port, port)
	if _, disabled, _ = tailStatus(ctx); disabled {
		return "", nil, failed
	}
	_, err = tailscaleCmd(ctx, 10*time.Second, "serve", "--bg", "--https="+strconv.Itoa(port), "http://"+net.JoinHostPort(host, strconv.Itoa(localPort)))
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			msg := strings.ToLower(string(exit.Stderr))
			if explicit && strings.Contains(msg, "doesn't support connecting to remote destinations") {
				return "", nil, fmt.Errorf("This Tailscale install can only proxy to localhost, and the server listens on %s. Restart it with `--host 127.0.0.1` or `--host 0.0.0.0`, then run this command again.", host)
			}
			if runtime.GOOS == "linux" && deniedServe.MatchString(msg) {
				return "", nil, errors.New("Tailscale refused the Serve config because this user is not its operator. Run `sudo tailscale set --operator=$USER` once, then run this command again.")
			}
		}
		return "", nil, failed
	}
	notes := []string{fmt.Sprintf("Tailscale Serve now maps %s to this server and persists across restarts. Remove it with `tailscale serve --https=%d --set-path=/ off`.", origin, port)}
	for range 5 {
		desc, result = probePairServer(ctx, origin)
		if result == "descriptor" {
			if desc.EnvironmentID != target.descriptor.EnvironmentID {
				return "", nil, conflict
			}
			return origin, notes, nil
		}
		select {
		case <-ctx.Done():
			return "", nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return origin, append(notes, "The HTTPS endpoint has not answered yet. First use can take a moment while Tailscale provisions certificates."), nil
}
