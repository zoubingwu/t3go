package server

import (
	"context"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	weburl "github.com/nationallibraryofnorway/whatwg-url/url"
)

type previewListener struct {
	pid, port int
	name      string
}

func (m *terminalManager) previewRoots() map[int]terminalKey {
	m.mu.Lock()
	defer m.mu.Unlock()
	roots := map[int]terminalKey{}
	for key, t := range m.sessions {
		if t.process != nil {
			roots[t.process.pid] = key
		}
	}
	return roots
}

func previewPort(address string) int {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return 0
	}
	switch host {
	case "*", "localhost", "127.0.0.1", "0.0.0.0", "::", "::1":
	default:
		return 0
	}
	n, _ := strconv.ParseUint(port, 10, 16)
	return int(n)
}

func commandPreviewListeners(ctx context.Context, tasks map[int]terminalTask) []previewListener {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	command := "lsof"
	args := []string{"-iTCP", "-sTCP:LISTEN", "-P", "-n", "-F", "pcn"}
	if runtime.GOOS == "windows" {
		command = "netstat.exe"
		args = []string{"-ano", "-p", "TCP"}
	}
	cmd := exec.CommandContext(ctx, command, args...)
	out := cappedOutput{limit: 1 << 20}
	cmd.Stdout = &out
	if cmd.Run() != nil || out.truncated {
		return nil
	}
	listeners := []previewListener{}
	var pid int
	var name string
	for line := range strings.SplitSeq(out.b.String(), "\n") {
		if runtime.GOOS == "windows" {
			fields := strings.Fields(line)
			if len(fields) == 5 && fields[0] == "TCP" && fields[3] == "LISTENING" {
				pid, _ := strconv.Atoi(fields[4])
				listeners = append(listeners, previewListener{pid, previewPort(fields[1]), tasks[pid].name})
			}
			continue
		}
		if len(line) < 2 {
			continue
		}
		switch line[0] {
		case 'p':
			pid, _ = strconv.Atoi(line[1:])
			name = ""
		case 'c':
			name = strings.TrimSpace(line[1:])
		case 'n':
			listeners = append(listeners, previewListener{pid, previewPort(line[1:]), name})
		}
	}
	return listeners
}

func (s *Server) previewListeners(ctx context.Context) map[int]object {
	out := map[int]object{}
	roots := s.terminals.previewRoots()
	if len(roots) == 0 || os.Getenv("T3CODE_PORT_DISCOVERY") == "0" {
		return out
	}
	table, e := terminalTaskList()
	if e != nil {
		return out
	}
	tasks := make(map[int]terminalTask, len(table))
	for _, task := range table {
		tasks[task.pid] = task
	}
	owners := map[int]terminalKey{}
	for _, task := range table {
		for pid, steps := task.pid, 0; pid > 1 && steps < len(table); steps++ {
			if owner, ok := roots[pid]; ok {
				owners[task.pid] = owner
				break
			}
			pid = tasks[pid].parent
		}
	}
	var listeners []previewListener
	if runtime.GOOS == "linux" {
		listeners = procPreviewListeners(ctx, tasks, owners)
	} else {
		listeners = commandPreviewListeners(ctx, tasks)
	}
	for _, l := range listeners {
		if l.port == 0 {
			continue
		}
		ref, ok := owners[l.pid]
		if existing := out[l.port]; existing != nil {
			if !ok {
				existing["terminal"] = nil
			}
			continue
		}
		var owner, name any
		if ok {
			owner = object{"threadId": ref.thread, "terminalId": ref.id}
		}
		if l.name != "" {
			name = l.name
		}
		out[l.port] = object{"host": "localhost", "port": l.port, "url": "http://localhost:" + strconv.Itoa(l.port), "pid": l.pid, "processName": name, "terminal": owner, "agent": nil}
	}
	return out
}

type previewTarget struct {
	url, host string
	port      int
}

func previewTargets(input object) []previewTarget {
	var targets []previewTarget
	seen := map[string]bool{}
	for _, elem := range arrayField(input, "configuredUrls") {
		raw, _ := elem.(string)
		u, err := weburl.Parse(raw)
		if err != nil || (u.Scheme() != "http" && u.Scheme() != "https") {
			continue
		}
		switch u.Hostname() {
		case "localhost", "127.0.0.1", "[::1]":
		case "0.0.0.0":
			u.SetHostname("localhost")
		default:
			continue
		}
		normalized := u.Href(false)
		if len(normalized) > 2048 || seen[normalized] {
			continue
		}
		seen[normalized] = true
		port := 80
		if u.Scheme() == "https" {
			port = 443
		}
		if u.Port() != "" {
			port, _ = strconv.Atoi(u.Port())
		}
		targets = append(targets, previewTarget{normalized, u.Hostname(), port})
	}
	return targets
}

// Configured pages may be probed. Never follow their redirects or send credentials.
var previewHTTP = &http.Client{Timeout: time.Second, Transport: &http.Transport{DisableKeepAlives: true}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func checkPreviewTarget(ctx context.Context, raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil {
		return false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return false
	}
	resp, err := previewHTTP.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case 301, 302, 303, 307, 308:
		return strings.TrimSpace(resp.Header.Get("Location")) != ""
	case 204, 205:
		return false
	}
	t, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";")
	t = strings.ToLower(strings.TrimSpace(t))
	return resp.StatusCode >= 200 && resp.StatusCode < 300 && (t == "text/html" || t == "application/xhtml+xml")
}

type previewProbe struct {
	pid     any
	ok      bool
	expires time.Time
}

func (s *Server) discoverPreviewServers(ctx context.Context, targets []previewTarget, cache map[string]previewProbe) []object {
	listeners := s.previewListeners(ctx)
	first := map[int]string{}
	visible := map[int]object{}
	for _, target := range targets {
		if _, ok := first[target.port]; !ok {
			first[target.port] = target.url
		}
		if visible[target.port] != nil {
			continue
		}
		l := listeners[target.port]
		key, _, _ := strings.Cut(target.url, "#")
		probe := cache[key]
		if !time.Now().Before(probe.expires) || probe.pid != l["pid"] {
			probe = previewProbe{l["pid"], checkPreviewTarget(ctx, target.url), time.Now().Add(15 * time.Second)}
			cache[key] = probe
		}
		if !probe.ok {
			continue
		}
		if l == nil {
			l = object{"host": target.host, "port": target.port, "pid": nil, "processName": nil, "terminal": nil}
		}
		visible[target.port] = maps.Clone(l)
		visible[target.port]["url"] = target.url
	}
	for port, l := range listeners {
		if l["terminal"] == nil || visible[port] != nil {
			continue
		}
		if raw := first[port]; raw != "" {
			l["url"] = raw
		}
		visible[port] = l
	}
	out := make([]object, 0, len(visible))
	for _, p := range slices.Sorted(maps.Keys(visible)) {
		out = append(out, visible[p])
	}
	return out
}

func (c *socket) streamLocalServers(ctx context.Context, f rpcFrame, acks <-chan struct{}) {
	if !c.allowed(f.ID, "orchestration:read") {
		return
	}
	targets := previewTargets(f.Payload)
	cache := map[string]previewProbe{}
	var prev []object
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		if prev != nil {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			if !c.hasForegroundClient() {
				continue
			}
		}
		list := c.discoverPreviewServers(ctx, targets, cache)
		if !reflect.DeepEqual(prev, list) {
			state := object{"servers": list, "scannedAt": now(), "configuredUrlProbing": true}
			if c.write(object{"_tag": "Chunk", "requestId": f.ID, "values": []object{state}}) != nil {
				return
			}
			prev = list
			select {
			case <-ctx.Done():
				return
			case <-acks:
			}
		}
	}
}
