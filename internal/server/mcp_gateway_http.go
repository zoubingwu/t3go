package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"reflect"
	"strings"
	"sync"
)

type gatewayRoute struct {
	g        gatewayService
	ctx      context.Context
	cancel   context.CancelFunc
	mu       sync.Mutex
	sessions map[string]bool
}

func (m *mcpThreadRegistry) bindGateway(token string, configured map[string]gatewayService) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.hashes[sha256.Sum256([]byte(token))]
	if c == nil {
		return
	}
	if c.routes == nil {
		c.routes = map[string]*gatewayRoute{}
	}
	for name, old := range c.routes {
		if g, ok := configured[name]; !ok || !reflect.DeepEqual(g.tr, old.g.tr) {
			old.cancel()
			delete(c.routes, name)
		}
	}
	for name, g := range configured {
		if c.routes[name] == nil {
			ctx, cancel := context.WithCancel(context.Background())
			c.routes[name] = &gatewayRoute{g: g, ctx: ctx, cancel: cancel, sessions: map[string]bool{}}
		}
	}
}
func (m *mcpThreadRegistry) endGateway(thread, name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range m.threads {
		if thread != "" && c.thread != thread {
			continue
		}
		for n, r := range c.routes {
			if name == "" || name == n {
				r.cancel()
				delete(c.routes, n)
			}
		}
	}
}
func (m *mcpThreadRegistry) lookupGateway(token, name string) *gatewayRoute {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c := m.hashes[sha256.Sum256([]byte(token))]; c != nil {
		return c.routes[name]
	}
	return nil
}
func (s *Server) activeGateway(caller mcpCaller, route *gatewayRoute) bool {
	if route.ctx.Err() != nil {
		return false
	}
	cfg, err := s.settings()
	if err != nil || cfg["mcpGatewayEnabled"] != true {
		return false
	}
	thread, err := threadRow(s.exportReaders, caller.thread)
	if err != nil || thread["deletedAt"] != nil || thread["providerInstanceId"] != caller.provider {
		return false
	}
	servers, _, err := s.agentToolSettings(thread)
	if err != nil {
		return false
	}
	current := asObject(servers[route.g.name])
	if current["enabled"] != true {
		return false
	}
	tr, ok := expandMcpTransport(asObject(current["transport"]))
	return ok && reflect.DeepEqual(tr, route.g.tr)
}
func gatewayHTTPError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(object{"error": code, "message": msg})
}

func (s *Server) gatewayHTTP(w http.ResponseWriter, r *http.Request) {
	if _, ok := r.Header["Origin"]; ok {
		w.WriteHeader(403)
		return
	}
	name := strings.TrimPrefix(r.URL.EscapedPath(), "/mcp/up/")
	if !validMcpName(name) {
		w.WriteHeader(404)
		return
	}
	switch r.Method {
	case "GET", "POST", "DELETE":
	default:
		w.Header().Set("Allow", "GET, POST, DELETE")
		w.WriteHeader(405)
		return
	}
	bearer := mcpBearer(r)
	caller, ok := s.mcpThreads.resolve(bearer)
	if !ok {
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		gatewayHTTPError(w, 401, "invalid_mcp_credential", "A valid T3 Code MCP credential is required.")
		return
	}
	route := s.mcpThreads.lookupGateway(bearer, name)
	if route == nil || !s.activeGateway(caller, route) {
		w.WriteHeader(404)
		return
	}
	session := r.Header.Get("Mcp-Session-Id")
	if session != "" {
		route.mu.Lock()
		owns := route.sessions[session]
		route.mu.Unlock()
		if !owns {
			w.WriteHeader(404)
			return
		}
	}
	var body []byte
	if r.Method == "POST" {
		var err error
		body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<20))
		if err != nil {
			w.WriteHeader(413)
			return
		}
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stop := context.AfterFunc(route.ctx, cancel)
	defer stop()
	// Recheck after any refresh; an in-flight grant cannot revive a revoked route.
	var refused string
	for attempt := 0; attempt < 2; attempt++ {
		tok, err := s.gatewayAccess(ctx, route.g, refused)
		if ctx.Err() != nil || !s.activeGateway(caller, route) {
			w.WriteHeader(404)
			return
		}
		if err != nil || tok == "" || tok == refused {
			gatewayHTTPError(w, 401, "mcp_sign_in_required", "Sign in to "+name+" in T3 Code, then try again.")
			return
		}
		req, err := http.NewRequestWithContext(ctx, r.Method, route.g.address(), bytes.NewReader(body))
		if err != nil {
			w.WriteHeader(502)
			return
		}
		for k, v := range toolVariables(route.g.tr, "headers") {
			if !strings.EqualFold(k, "authorization") {
				req.Header.Set(k, v.(string))
			}
		}
		for k, v := range r.Header {
			key := strings.ToLower(k)
			if key == "accept" || key == "content-type" || key == "last-event-id" || strings.HasPrefix(key, "mcp-") {
				req.Header[k] = v
			}
		}
		if req.Header.Get("Content-Type") == "" && r.Method == "POST" {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := noGatewayRedirect.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				w.WriteHeader(404)
			} else {
				w.WriteHeader(502)
			}
			return
		}
		if resp.StatusCode == 401 {
			resp.Body.Close()
			refused = tok
			continue
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			gatewayHTTPError(w, 502, "mcp_upstream_redirect", name+" answered with a redirect.")
			return
		}
		if resp.StatusCode < 300 {
			route.mu.Lock()
			if id := resp.Header.Get("Mcp-Session-Id"); id != "" {
				route.sessions[id] = true
			}
			if r.Method == "DELETE" {
				delete(route.sessions, session)
			}
			route.mu.Unlock()
		}
		for k, v := range resp.Header {
			n := strings.ToLower(k)
			if n == "content-type" || strings.HasPrefix(n, "mcp-") {
				w.Header()[k] = v
			}
		}
		w.WriteHeader(resp.StatusCode)
		buf := make([]byte, 32*1024)
		for {
			n, e := resp.Body.Read(buf)
			if n > 0 {
				if _, err = w.Write(buf[:n]); err != nil {
					return
				}
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
			}
			if e != nil {
				return
			}
		}
	}
	gatewayHTTPError(w, 401, "mcp_sign_in_required", "Sign in to "+name+" in T3 Code, then try again.")
}

// A settings mutation ends open relays. The next request checks its binding
// against the effective configuration before reusing its upstream session.
func (m *mcpThreadRegistry) interruptGatewayStreams(thread string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range m.threads {
		if thread != "" && thread != c.thread {
			continue
		}
		for name, r := range c.routes {
			r.cancel()
			r.mu.Lock()
			sessions := maps.Clone(r.sessions)
			r.mu.Unlock()
			ctx, cancel := context.WithCancel(context.Background())
			c.routes[name] = &gatewayRoute{g: r.g, ctx: ctx, cancel: cancel, sessions: sessions}
		}
	}
}
