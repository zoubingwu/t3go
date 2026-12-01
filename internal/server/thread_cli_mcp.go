package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

type threadToolClient struct {
	origin, token, session, protocol string
	client                           *http.Client
	nextID                           int
}

func newThreadToolClient(origin, token string) *threadToolClient {
	dialer := &net.Dialer{ControlContext: localControlDial}
	client := &http.Client{Transport: &http.Transport{DialContext: dialer.DialContext}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &threadToolClient{origin: origin, token: token, client: client}
}
func (m *threadToolClient) close() {
	defer m.client.CloseIdleConnections()
	if m.session != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, _ = m.send(ctx, http.MethodDelete, nil)
	}
}

type toolEnvelope struct {
	ID     string
	Result json.RawMessage
	Error  *struct {
		Code    int
		Message string
	}
}

func (m *threadToolClient) send(ctx context.Context, verb string, msg object) (toolEnvelope, error) {
	var envelope toolEnvelope
	var body io.Reader
	if msg != nil {
		body = strings.NewReader(jsonValue(msg))
	}
	req, err := http.NewRequestWithContext(ctx, verb, m.origin+"/mcp", body)
	if err != nil {
		return envelope, err
	}
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+m.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if m.session != "" {
		req.Header.Set("Mcp-Session-Id", m.session)
	}
	if m.protocol != "" {
		req.Header.Set("Mcp-Protocol-Version", m.protocol)
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return envelope, fmt.Errorf("Could not reach the T3 Code server at %s. fetch failed", m.origin)
	}
	defer resp.Body.Close()
	if id := resp.Header.Get("Mcp-Session-Id"); id != "" {
		m.session = id
	}
	if resp.StatusCode/100 != 2 {
		return envelope, fmt.Errorf("Could not reach the T3 Code server at %s. T3 Code MCP endpoint responded with HTTP %d.", m.origin, resp.StatusCode)
	}
	if msg == nil || msg["id"] == nil {
		_, err = io.Copy(io.Discard, resp.Body)
		return envelope, err
	}
	err = json.NewDecoder(resp.Body).Decode(&envelope)
	if err != nil || envelope.ID != msg["id"] {
		return toolEnvelope{}, fmt.Errorf("Could not reach the T3 Code server at %s. T3 Code MCP %s failed.", m.origin, msg["method"])
	}
	return envelope, nil
}
func (m *threadToolClient) request(ctx context.Context, method string, params object) (toolEnvelope, error) {
	id := fmt.Sprintf("t3-cli-%d", m.nextID)
	m.nextID++
	return m.send(ctx, http.MethodPost, object{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
}
func (m *threadToolClient) initialize(ctx context.Context) error {
	reply, err := m.request(ctx, "initialize", object{"protocolVersion": "2025-06-18", "capabilities": object{}, "clientInfo": object{"name": "t3-thread-cli", "version": "0.0.0"}})
	if err != nil {
		return err
	}
	var result struct{ ProtocolVersion string }
	if json.Unmarshal(reply.Result, &result) != nil || result.ProtocolVersion == "" {
		return fmt.Errorf("Could not reach the T3 Code server at %s. T3 Code MCP initialize failed.", m.origin)
	}
	m.protocol = result.ProtocolVersion
	_, err = m.send(ctx, http.MethodPost, object{"jsonrpc": "2.0", "method": "notifications/initialized"})
	return err
}
func unexpectedTool(name string) error {
	return fmt.Errorf("The server sent an unexpected %s result. Update the t3 CLI to match the server.", name)
}
func (m *threadToolClient) call(ctx context.Context, name string, args object, out any) error {
	reply, err := m.request(ctx, "tools/call", object{"name": name, "arguments": args})
	if err != nil {
		return err
	}
	if e := reply.Error; e != nil {
		if e.Code == -32602 && e.Message == "Tool '"+name+"' not found" {
			return fmt.Errorf("This T3 Code server has no %s tool. Update T3 Code, then retry.", name)
		}
		reason := "request"
		if e.Code == -32602 {
			reason = "arguments"
		}
		lines := strings.Split(e.Message, "\n")
		for i, l := range lines {
			lines[i] = strings.TrimSpace(l)
		}
		return fmt.Errorf("The server refused the %s: %s", reason, strings.Join(lines, " "))
	}
	var r struct {
		IsError           bool
		StructuredContent json.RawMessage
		Content           []struct{ Text string }
	}
	if json.Unmarshal(reply.Result, &r) != nil {
		return unexpectedTool(name)
	}
	if r.IsError {
		for _, part := range r.Content {
			if part.Text != "" {
				var failure struct {
					Tag     string `json:"_tag"`
					Message string
				}
				if json.Unmarshal([]byte(part.Text), &failure) == nil && failure.Tag == "OrchestratorMcpFailure" {
					return errors.New(failure.Message)
				}
				return errors.New(part.Text)
			}
		}
		return errors.New("The tool call failed.")
	}
	if len(r.StructuredContent) == 0 || bytes.Equal(r.StructuredContent, []byte("null")) || json.Unmarshal(r.StructuredContent, out) != nil {
		return unexpectedTool(name)
	}
	return nil
}
