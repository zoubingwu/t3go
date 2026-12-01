package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var inactiveTail = regexp.MustCompile("(?is)not logged in|logged out|needs? login|doesn't appear to be running|tailscaled\\.service not running|tailscale is stopped|tailscaled: the system cannot find the file specified|failed to connect to local tailscale.*(connection refused|no such file or directory|cannot find the file)")
var dialedTarget = regexp.MustCompile(`(?i)^(https?|tcp)://(?:[^@/?#]*@)?(\[[^\]]*\]|[^/?#:]*)(?::(\d*))?`)
var decimalTarget = regexp.MustCompile(`^[0-9]+$`)

type tailRoute struct {
	port, owner, host, mount, ambiguous string
	web, shared, uncertain              bool
}

func (r tailRoute) off() []string {
	args := []string{"serve"}
	if r.shared {
		args = append(args, "--service="+r.owner)
	}
	if r.web {
		args = append(args, "--https="+r.port, "--set-path="+r.mount)
	} else {
		args = append(args, "--tcp="+r.port)
	}
	return append(args, "off")
}

func (r tailRoute) former(name string) bool {
	return !r.shared && r.web && name != "" && !strings.EqualFold(name, r.host)
}

func (r tailRoute) describe(name string) string {
	where := "port " + r.port
	if r.web {
		where += " at " + r.mount
	}
	where += " here"
	cmd := `"tailscale ` + strings.Join(r.off(), " ") + `"`
	switch {
	case r.owner == "foreground":
		return where + `; stop the "tailscale serve" command that runs it`
	case r.former(name):
		return where + " under " + r.host + `, a former name of this machine, which "tailscale serve ... off" cannot reach; run "tailscale serve reset" and set up your other routes again`
	case !r.shared && r.web && name == "":
		return where + " under " + r.host + "; if that is this machine's current name, turn it off with " + cmd
	case r.uncertain:
		return where + ", and its target " + r.ambiguous + " might be another service on this port; check it, then turn it off with " + cmd
	default:
		return where + "; turn it off with " + cmd
	}
}

func (r *tailRoute) matches(proxy, host string, port int) bool {
	if r.web {
		switch {
		case decimalTarget.MatchString(proxy):
			proxy = "http://127.0.0.1:" + proxy
		case strings.HasPrefix(proxy, "https+insecure://"):
			proxy = "https://" + strings.TrimPrefix(proxy, "https+insecure://")
		case strings.HasPrefix(proxy, "unix:"):
			return false
		case !strings.HasPrefix(proxy, "https://") && !strings.HasPrefix(proxy, "http://"):
			proxy = "http://" + proxy
		}
	} else {
		if strings.HasPrefix(proxy, "unix:") {
			return false
		}
		proxy = "tcp://" + proxy
	}
	m := dialedTarget.FindStringSubmatch(proxy)
	if m == nil {
		return false
	}
	dst := 80
	if strings.EqualFold(m[1], "https") {
		dst = 443
	}
	if m[3] != "" {
		n, err := strconv.Atoi(m[3])
		if err != nil {
			return false
		}
		dst = n
	}
	if dst != port {
		return false
	}
	addr := normalizedHost(m[2])
	ip, err := netip.ParseAddr(addr)
	if err == nil {
		addr = ip.Unmap().String()
	} else if strings.HasPrefix(addr, "::ffff:") {
		addr = strings.TrimPrefix(addr, "::ffff:")
	}
	if addr == "0.0.0.0" {
		addr = "127.0.0.1"
	}
	if addr == host {
		return true
	}
	_, parseErr := netip.ParseAddr(addr)
	ambiguousName := parseErr != nil && !strings.Contains(addr, ":")
	eitherLoopback := addr == "::" && (host == "127.0.0.1" || host == "::1")
	if ambiguousName || eitherLoopback {
		r.uncertain, r.ambiguous = true, m[2]
		return true
	}
	return false
}

var badTailStatus = errors.New("unreadable Tailscale Serve status")

type tailFields map[string]json.RawMessage

func tailObject(raw json.RawMessage) (tailFields, error) {
	if len(raw) == 0 || raw[0] != '{' {
		return nil, badTailStatus
	}
	var fields tailFields
	err := json.Unmarshal(raw, &fields)
	return fields, err
}

func (f tailFields) entries(key string) ([]policyField, error) {
	raw, ok := f[key]
	if !ok {
		return nil, nil
	}
	if len(raw) == 0 || raw[0] != '{' {
		return nil, badTailStatus
	}
	return policyFields(raw), nil
}

func routesInConfig(config tailFields, scope tailRoute, host string, port int) ([]tailRoute, error) {
	var routes []tailRoute
	add := func(raw json.RawMessage, key string, r tailRoute) error {
		fields, err := tailObject(raw)
		if err != nil {
			return err
		}
		proxy, ok := fields[key]
		if !ok {
			return nil
		}
		var value string
		if len(proxy) == 0 || proxy[0] != '"' || json.Unmarshal(proxy, &value) != nil {
			return badTailStatus
		}
		if r.port != "" && r.matches(value, host, port) {
			routes = append(routes, r)
		}
		return nil
	}
	tcp, err := config.entries("TCP")
	if err != nil {
		return nil, err
	}
	for _, f := range tcp {
		r := scope
		r.port = tailPort(f.name)
		if err := add(f.raw, "TCPForward", r); err != nil {
			return nil, err
		}
	}
	web, err := config.entries("Web")
	if err != nil {
		return nil, err
	}
	for _, f := range web {
		site, err := tailObject(f.raw)
		if err != nil {
			return nil, err
		}
		handlers, err := site.entries("Handlers")
		if err != nil {
			return nil, err
		}
		index := strings.LastIndex(f.name, ":")
		r := scope
		r.web = true
		r.port = tailPort(f.name[index+1:])
		if index >= 0 {
			r.host = f.name[:index]
		} else if len(f.name) > 0 {
			r.host = f.name[:len(f.name)-1]
		}
		for _, h := range handlers {
			r.mount = h.name
			if err := add(h.raw, "Proxy", r); err != nil {
				return nil, err
			}
		}
	}
	return routes, nil
}

func tailPort(s string) string {
	n, ok := jsNumber(s)
	if !ok || n != float64(int(n)) {
		return ""
	}
	return strconv.Itoa(int(n))
}

func policyRoutes(ctx context.Context, host string, port int) ([]tailRoute, error) {
	raw, err := tailscaleCmd(ctx, 3500*time.Millisecond, "serve", "status", "--json")
	if err != nil {
		var exit *exec.ExitError
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return nil, nil
		}
		if errors.As(err, &exit) && !strings.Contains(strings.ToLower(string(exit.Stderr)), "handler does not exist") && inactiveTail.Match(exit.Stderr) {
			return nil, nil
		}
		return nil, err
	}
	return parsePolicyRoutes(raw, host, port)
}

func parsePolicyRoutes(raw []byte, host string, port int) ([]tailRoute, error) {
	ordered, err := legacyJSONStringify(raw)
	if err != nil {
		return nil, err
	}
	if ordered == "null" {
		return nil, nil
	}
	root, err := tailObject(json.RawMessage(ordered))
	if err != nil {
		return nil, err
	}
	routes, err := routesInConfig(root, tailRoute{}, host, port)
	if err != nil {
		return nil, err
	}
	for _, key := range []string{"Services", "Foreground"} {
		items, err := root.entries(key)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			owner := item.name
			if key == "Foreground" {
				owner = "foreground"
			}
			cfg, err := tailObject(item.raw)
			if err != nil {
				return nil, err
			}
			sub, err := routesInConfig(cfg, tailRoute{owner: owner, shared: true}, host, port)
			if err != nil {
				return nil, err
			}
			routes = append(routes, sub...)
		}
	}
	return routes, nil
}

func (c Config) closePolicyRoutes(ctx context.Context) error {
	read := func() ([]tailRoute, error) {
		routes, err := policyRoutes(ctx, c.Host, c.Port)
		if err == nil {
			return routes, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		detail := "so the server does not start until Tailscale Serve can be checked"
		if errors.Is(err, context.DeadlineExceeded) {
			detail += ", and Tailscale did not answer; open Tailscale and finish setting it up, or remove it"
		}
		return nil, c.policy.refuse("remote clients", detail)
	}
	found, err := read()
	if err != nil || len(found) == 0 {
		return err
	}
	name := ""
	for _, r := range found {
		if r.web && !r.shared {
			name, _, _ = tailStatus(ctx)
			break
		}
	}
	for _, r := range found {
		if r.shared || r.uncertain || r.web && (name == "" || r.former(name)) {
			continue
		}
		if _, err := tailscaleCmd(ctx, 10*time.Second, r.off()...); err != nil {
			fmt.Fprintln(os.Stderr, "Tailscale Serve route could not be turned off")
		}
	}
	left, err := read()
	if err != nil {
		return err
	}
	if len(left) > 0 {
		names := make([]string, len(left))
		for i, r := range left {
			names[i] = r.describe(name)
		}
		return c.policy.refuse("remote clients", "so the server does not start while Tailscale Serve forwards "+strings.Join(names, ", and "))
	}
	return nil
}

func (s *Server) startServeRoute(ctx context.Context, addr *net.TCPAddr) func() {
	host := addr.IP.String()
	if addr.IP.IsUnspecified() {
		host = "127.0.0.1"
	}
	port := strconv.Itoa(s.TailscalePort)
	cleanup := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 17*time.Second)
		defer cancel()
		routes, err := policyRoutes(ctx, host, addr.Port)
		if err != nil {
			return
		}
		name, _, err := tailStatus(ctx)
		if err != nil || name == "" {
			return
		}
		for _, r := range routes {
			if !r.shared && !r.uncertain && r.port == port && r.web && r.mount == "/" && strings.EqualFold(name, r.host) {
				tailscaleCmd(ctx, 10*time.Second, r.off()...)
				return
			}
		}
	}
	available, err := serveRootAvailable(ctx, s.TailscalePort, addr.Port, host)
	if err != nil || !available {
		fmt.Fprintln(os.Stderr, "Tailscale Serve left off; its port is occupied or its current routes could not be read")
		return cleanup
	}
	if _, disabled, _ := tailStatus(ctx); !disabled {
		_, err = tailscaleCmd(ctx, 10*time.Second, "serve", "--bg", "--https="+port, "http://"+net.JoinHostPort(host, strconv.Itoa(addr.Port)))
		if err == nil {
			return cleanup
		}
	}
	fmt.Fprintln(os.Stderr, "Failed to configure Tailscale Serve")
	return func() {}
}
