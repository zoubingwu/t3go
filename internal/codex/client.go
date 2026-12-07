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
	// StdoutLine consumes provider messages outside the JSON-RPC stream.
	StdoutLine      func(string) (bool, error)
	Initialization  Object
	cmd             *exec.Cmd
	in              io.WriteCloser
	out             *bufio.Scanner
	jsonRPC         bool
	next            int
	mu              sync.Mutex
	Event           func(Frame) error
	InterruptAck    func()
	RestartRejected func(string, string)
	controlID       int
	controls        map[string]controlRequest
	closed          chan struct{}
}

func Open(cmd *exec.Cmd, version string, checkVersion func(string) error) (*Client, error) {
	c, e := StartStdio(cmd, false)
	if e != nil {
		return nil, e
	}
	c.Initialization, e = c.Call("initialize", Object{"clientInfo": Object{"name": "T3 Code", "title": "T3 Code", "version": version}, "capabilities": Object{"experimentalApi": true}})
	if e == nil && checkVersion != nil {
		e = checkVersion(c.Version())
	}
	if e == nil {
		e = c.send(Object{"method": "initialized"})
	}
	if e != nil {
		c.Close()
		return nil, e
	}
	return c, nil
}

// StartStdio starts the transport without a provider-specific handshake.
func StartStdio(cmd *exec.Cmd, jsonRPC bool) (*Client, error) {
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
	return &Client{jsonRPC: jsonRPC, cmd: cmd, in: stdin, out: reader, controls: make(map[string]controlRequest), closed: make(chan struct{})}, nil
}

func (c *Client) Notify(method string, params Object) error {
	frame := Object{"method": method}
	if params != nil {
		frame["params"] = params
	}
	return c.send(frame)
}

func (c *Client) Reject(f Frame) error {
	return c.send(Object{"id": f.ID, "error": Object{"code": -32601, "message": "Method not found"}})
}
func (c *Client) Version() string {
	userAgent := stringField(c.Initialization, "userAgent")
	_, suffix, ok := strings.Cut(userAgent, "/")
	if fields := strings.Fields(suffix); ok && len(fields) > 0 {
		return fields[0]
	}
	return ""
}

func (c *Client) Close() { close(c.closed); c.in.Close(); _ = c.cmd.Process.Kill(); _ = c.cmd.Wait() }
func (c *Client) send(v Object) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.jsonRPC {
		v["jsonrpc"] = "2.0"
	}
	return json.NewEncoder(c.in).Encode(v)
}
func (c *Client) nextFrame() (Frame, error) {
	var f Frame
	for c.out.Scan() {
		if c.StdoutLine != nil {
			if handled, err := c.StdoutLine(c.out.Text()); err != nil {
				return f, err
			} else if handled {
				continue
			}
		}
		err := json.Unmarshal(c.out.Bytes(), &f)
		return f, err
	}
	if err := c.out.Err(); err != nil {
		return f, err
	}
	return f, io.EOF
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
	return c.CallUntil(method, p, nil)
}

// CallWithTimeout is for the single reader after a turn finishes. A timeout
// retires the app-server so no later call can consume an abandoned response.
func (c *Client) CallWithTimeout(method string, p Object, timeout time.Duration) (Object, error) {
	killed := make(chan struct{})
	timer := time.AfterFunc(timeout, func() {
		_ = c.cmd.Process.Kill()
		close(killed)
	})
	result, err := c.Call(method, p)
	if !timer.Stop() {
		<-killed
		return nil, context.DeadlineExceeded
	}
	return result, err
}

// CallUntil lets a provider finish the request with a protocol-specific notification.
func (c *Client) CallUntil(method string, p Object, completion func(Frame) (Object, error)) (Object, error) {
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
			if completion != nil && len(f.ID) == 0 {
				if result, err := completion(f); result != nil || err != nil {
					return result, err
				}
			}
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
