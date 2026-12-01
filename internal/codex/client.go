// Package codex speaks the installed Codex app-server's stdio protocol.
package codex

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"
)

type Object = map[string]any
type Frame struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params Object          `json:"params"`
	Result Object          `json:"result"`
	Error  *struct {
		Code    int
		Message string
	} `json:"error"`
}
type InterruptError struct{ Message string }

func (e *InterruptError) Error() string { return "turn/interrupt: " + e.Message }

type Client struct {
	cmd             *exec.Cmd
	in              io.WriteCloser
	out             *bufio.Scanner
	next            int
	mu              sync.Mutex
	Event           func(Frame) error
	InterruptAck    func()
	RestartRejected func(string, string)
	controlID       int
	controls        map[string]chan error
	closed          chan struct{}
}

func Open(cmd *exec.Cmd, version string) (*Client, error) {
	stdout, e := cmd.StdoutPipe()
	if e != nil {
		return nil, e
	}
	stdin, e := cmd.StdinPipe()
	if e != nil {
		return nil, e
	}
	if e = cmd.Start(); e != nil {
		return nil, e
	}
	reader := bufio.NewScanner(stdout)
	reader.Buffer(make([]byte, 65536), 32<<20)
	c := &Client{cmd: cmd, in: stdin, out: reader, controls: make(map[string]chan error), closed: make(chan struct{})}
	_, e = c.Call("initialize", Object{"clientInfo": Object{"name": "T3 Code", "title": "T3 Code", "version": version}, "capabilities": Object{"experimentalApi": true}})
	if e == nil {
		e = c.send(Object{"method": "initialized"})
	}
	if e != nil {
		c.Close()
		return nil, e
	}
	return c, nil
}
func (c *Client) Close() { close(c.closed); c.in.Close(); _ = c.cmd.Process.Kill(); _ = c.cmd.Wait() }
func (c *Client) send(v Object) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return json.NewEncoder(c.in).Encode(v)
}
func (c *Client) nextFrame() (Frame, error) {
	var f Frame
	if !c.out.Scan() {
		if e := c.out.Err(); e != nil {
			return f, e
		}
		return f, io.EOF
	}
	e := json.Unmarshal(c.out.Bytes(), &f)
	return f, e
}
func (c *Client) handle(f Frame) error {
	if f.Method == "" {
		c.controlReply(f)
		if f.Error != nil && c.RestartRejected != nil {
			var id string
			if json.Unmarshal(f.ID, &id) == nil && strings.HasPrefix(id, "restart:") {
				c.RestartRejected(strings.TrimPrefix(id, "restart:"), f.Error.Message)
			}
		}
		if string(f.ID) == `"interrupt"` {
			if f.Error != nil {
				return &InterruptError{Message: f.Error.Message}
			}
			if c.InterruptAck != nil {
				c.InterruptAck()
			}
		}
		return nil
	}
	if c.Event != nil {
		return c.Event(f)
	}
	if len(f.ID) > 0 && f.Method != "" {
		return c.send(Object{"id": f.ID, "error": Object{"code": -32601, "message": "unsupported provider request"}})
	}
	return nil
}

// Interrupt has its own JSON-RPC id so it can be written while the turn loop owns the reader.
func (c *Client) Interrupt(threadID, turnID string) error {
	return c.send(Object{"id": "interrupt", "method": "turn/interrupt", "params": Object{"threadId": threadID, "turnId": turnID}})
}

func (c *Client) InterruptForRestart(threadID, turnID string) error {
	return c.send(Object{"id": "restart:" + turnID, "method": "turn/interrupt", "params": Object{"threadId": threadID, "turnId": turnID}})
}

func (c *Client) Reply(f Frame, result Object) error {
	return c.send(Object{"id": f.ID, "result": result})
}
func (c *Client) Call(method string, p Object) (Object, error) {
	c.next++
	id := c.next
	if err := c.send(Object{"id": id, "method": method, "params": p}); err != nil {
		return nil, err
	}
	for {
		f, e := c.nextFrame()
		if e != nil {
			return nil, e
		}
		if f.Method != "" {
			if e = c.handle(f); e != nil {
				return nil, e
			}
			continue
		}
		if string(f.ID) != fmt.Sprint(id) {
			if e = c.handle(f); e != nil {
				return nil, e
			}
			continue
		}
		if f.Error != nil {
			return nil, &RequestError{Code: f.Error.Code, Message: method + ": " + f.Error.Message}
		}
		return f.Result, nil
	}
}
func (c *Client) Read() error {
	f, e := c.nextFrame()
	if e != nil {
		return e
	}
	return c.handle(f)
}
func Mode(mode string) (Object, error) {
	p := Object{"approvalPolicy": "on-request", "approvalsReviewer": "user", "sandboxPolicy": Object{"type": "workspaceWrite"}}
	switch mode {
	case "approval-required":
		p["approvalPolicy"] = "untrusted"
		p["sandboxPolicy"] = Object{"type": "readOnly"}
	case "auto-accept-edits":
	case "auto":
		p["approvalsReviewer"] = "auto_review"
	case "full-access":
		p["approvalPolicy"] = Object{"granular": Object{"mcp_elicitations": true, "request_permissions": false, "rules": false, "sandbox_approval": false, "skill_approval": false}}
		p["sandboxPolicy"] = Object{"type": "dangerFullAccess"}
	default:
		return nil, errors.New("invalid runtime mode")
	}
	return p, nil
}

func Discover(parent context.Context, version string, command func(context.Context) (*exec.Cmd, error)) Object {
	ctx, cancel := context.WithTimeout(parent, 12*time.Second)
	defer cancel()
	cmd, e := command(ctx)
	v := Object{"instanceId": "codex", "driver": "codex", "displayName": "Codex", "installed": e == nil, "enabled": true, "version": nil, "status": "error", "auth": Object{"status": "unknown"}, "models": []Object{}, "slashCommands": []Object{}, "skills": []Object{}, "checkedAt": time.Now().UTC().Format(time.RFC3339Nano)}
	if e != nil {
		v["message"] = e.Error()
		if errors.Is(e, exec.ErrNotFound) {
			v["message"] = "Codex CLI is not installed."
		}
		return v
	}
	probe := exec.CommandContext(ctx, cmd.Path, "--version")
	probe.Dir, probe.Env = cmd.Dir, cmd.Env
	if b, e := probe.Output(); e == nil {
		var name, ver string
		if _, e = fmt.Sscan(string(b), &name, &ver); e == nil {
			v["version"] = ver
		}
	}
	c, e := Open(cmd, version)
	if e != nil {
		v["message"] = e.Error()
		return v
	}
	defer c.Close()
	acct, e := c.Call("account/read", Object{"refreshToken": false})
	if e != nil {
		v["message"] = e.Error()
		return v
	}
	auth := Object{"status": "unauthenticated"}
	if a, ok := acct["account"].(map[string]any); ok {
		auth["status"] = "authenticated"
		if t, ok := a["type"].(string); ok {
			auth["type"] = t
		}
	}
	v["auth"] = auth
	var cursor any
	seen := map[string]bool{}
	models := []Object{}
	for {
		p := Object{"limit": 100}
		if cursor != nil {
			p["cursor"] = cursor
		}
		page, e := c.Call("model/list", p)
		if e != nil {
			v["message"] = e.Error()
			return v
		}
		items, _ := page["data"].([]any)
		for _, item := range items {
			m, _ := item.(map[string]any)
			slug, _ := m["model"].(string)
			if slug == "" {
				slug, _ = m["id"].(string)
			}
			if slug == "" {
				continue
			}
			name, _ := m["displayName"].(string)
			if name == "" {
				name = slug
			}
			def, _ := m["isDefault"].(bool)
			models = append(models, Object{"slug": slug, "name": name, "isCustom": false, "isDefault": def, "capabilities": nil})
		}
		next, _ := page["nextCursor"].(string)
		if next == "" || seen[next] {
			break
		}
		seen[next] = true
		cursor = next
	}
	v["models"] = models
	v["status"] = "ready"
	if auth["status"] == "unauthenticated" {
		v["status"] = "warning"
	}
	return v
}
