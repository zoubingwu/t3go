package server

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

type mcpThreadCredential struct {
	routes                             map[string]*gatewayRoute
	hookRequests                       []pushHookApproval
	forge                              bool
	forgeUntil                         time.Time
	token, thread, provider, namespace string
	last                               time.Time
	browser, device                    bool
	users                              int
	idle                               *time.Timer
}

type mcpThreadRegistry struct {
	mu      sync.Mutex
	threads map[string]*mcpThreadCredential
	hashes  map[[32]byte]*mcpThreadCredential
}

func (m *mcpThreadRegistry) remove(c *mcpThreadCredential) {
	for _, r := range c.routes {
		r.cancel()
	}
	if c.idle != nil {
		c.idle.Stop()
	}
	delete(m.hashes, sha256.Sum256([]byte(c.token)))
	delete(m.threads, c.thread)
}

func (m *mcpThreadRegistry) close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range m.threads {
		m.remove(c)
	}
}

func (c *mcpThreadCredential) expired(now time.Time) bool {
	const ttl = 24 * time.Hour
	return now.Sub(c.last) > ttl || now.UnixMilli()-c.last.UnixMilli() > ttl.Milliseconds()
}

func (m *mcpThreadRegistry) resolve(token string) (mcpCaller, bool) {
	if len(token) != 43 {
		return mcpCaller{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.hashes[sha256.Sum256([]byte(token))]
	if c == nil {
		return mcpCaller{}, false
	}
	now := time.Now()
	if c.expired(now) {
		m.remove(c)
		return mcpCaller{}, false
	}
	c.last = now
	return mcpCaller{browser: c.browser, thread: c.thread, provider: c.provider, namespace: c.namespace}, true
}

func (m *mcpThreadRegistry) acquire(thread, provider string, browser, device bool) (string, func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.threads[thread]
	if c != nil && (c.provider != provider || c.browser != browser || c.device != device || c.expired(time.Now())) {
		m.remove(c)
		c = nil
	}
	if c == nil {
		if m.threads == nil {
			m.threads = map[string]*mcpThreadCredential{}
			m.hashes = map[[32]byte]*mcpThreadCredential{}
		}
		var raw [32]byte
		rand.Read(raw[:])
		c = &mcpThreadCredential{thread: thread, provider: provider, namespace: uuid.NewString(), token: base64.RawURLEncoding.EncodeToString(raw[:]), browser: browser, device: device}
		m.threads[thread] = c
		m.hashes[sha256.Sum256([]byte(c.token))] = c
	}
	if c.idle != nil {
		c.idle.Stop()
		c.idle = nil
	}
	c.last = time.Now()
	c.users++
	return c.token, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		c.users--
		if m.threads[thread] != c || c.users != 0 {
			return
		}
		// Native-resumable Codex sessions keep their MCP credential during the idle grace period.
		var timer *time.Timer
		timer = time.AfterFunc(2*time.Minute, func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			if m.threads[thread] == c && c.users == 0 && c.idle == timer {
				m.remove(c)
			}
		})
		c.idle = timer
	}
}

func (s *Server) codexMcpConfig(thread object, instance string, stdio object) (object, bool, string, func()) {
	id := rawString(thread, "id")
	browser, device := s.threadToolCapabilities(thread)
	token, release := s.mcpThreads.acquire(id, instance, browser, device)
	direct := []string{"t3_thread_wait", "delegate_task"}
	regular := object{"url": s.mcpEndpoint, "tool_timeout_sec": 3900, "http_headers": object{"Authorization": "Bearer " + token}}
	blocking := maps.Clone(regular)
	regular["disabled_tools"] = direct
	blocking["enabled_tools"] = direct
	blocking["omit_tools_from"] = []string{"code_mode", "deferred"}
	config := object{"mcp_servers.t3-code": regular, "mcp_servers.t3-code-direct": blocking, "shell_environment_policy.set.T3CODE_THREAD_ID": id,
		"tools.update_plan.enabled": true, "mcp_optional_startup_grace_ms": 10000, "features.concurrent_reasoning_summaries": true}
	for name, v := range stdio {
		if _, ok := asObject(v)["command"].(string); ok && !strings.Contains(name, ".") {
			config["mcp_servers."+name+".env.T3CODE_THREAD_ID"] = id
		}
	}
	return config, browser, token, release
}

func (s *Server) threadMcpCredential(thread object, instance string) (string, func()) {
	browser, device := s.threadToolCapabilities(thread)
	return s.mcpThreads.acquire(rawString(thread, "id"), instance, browser, device)
}

func (s *Server) threadToolCapabilities(thread object) (browser, device bool) {
	settings, _ := s.settings()
	overrides := asObject(asObject(settings[projectOverrides])[rawString(thread, "projectId")])
	flag := func(key string) bool {
		if v, ok := overrides[key].(bool); ok {
			return v
		}
		return settings[key] == true
	}
	return flag("enableAgentBrowserAccess"), settings["enableDeviceSupport"] == true && flag("enableAgentDeviceAccess")
}
