package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
)

type acpBridge struct {
	endpoint, authorization string
	client                  http.Client
	mu                      sync.Mutex
	session, protocol       string
	out                     *json.Encoder
}

func (b *acpBridge) emit(raw json.RawMessage) error {
	var list []json.RawMessage
	if len(raw) > 0 && raw[0] == '[' {
		if err := json.Unmarshal(raw, &list); err != nil {
			return err
		}
		for _, v := range list {
			if err := b.emit(v); err != nil {
				return err
			}
		}
		return nil
	}
	var envelope struct {
		Result struct{ ProtocolVersion string }
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if v := envelope.Result.ProtocolVersion; v != "" {
		b.protocol = v
	}
	return b.out.Encode(raw)
}

func (b *acpBridge) forward(ctx context.Context, line []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.endpoint, bytes.NewReader(line))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", b.authorization)
	b.mu.Lock()
	if b.protocol != "" {
		req.Header.Set("Mcp-Protocol-Version", b.protocol)
	}
	if b.session != "" {
		req.Header.Set("Mcp-Session-Id", b.session)
	}
	b.mu.Unlock()
	resp, err := b.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if session := resp.Header.Get("Mcp-Session-Id"); session != "" {
		b.mu.Lock()
		b.session = session
		b.mu.Unlock()
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("T3 Code MCP endpoint responded with HTTP %d.", resp.StatusCode)
	}
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		scan := bufio.NewScanner(resp.Body)
		scan.Buffer(make([]byte, 65536), 32<<20)
		var lines []string
		for scan.Scan() {
			field := scan.Text()
			if data, ok := strings.CutPrefix(field, "data:"); ok {
				lines = append(lines, strings.TrimPrefix(data, " "))
			}
			if field == "" && len(lines) > 0 {
				if err := b.emit(json.RawMessage(strings.Join(lines, "\n"))); err != nil {
					return err
				}
				lines = nil
			}
		}
		return scan.Err()
	}
	var raw json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	return b.emit(raw)
}

// ACP agents launch the packaged binary as a stdio MCP server for the current thread.
func ACPBridgeCLI(ctx context.Context) int {
	b := acpBridge{endpoint: os.Getenv("T3_ACP_MCP_ENDPOINT"), authorization: os.Getenv("T3_ACP_MCP_AUTHORIZATION"), out: json.NewEncoder(os.Stdout)}
	if b.endpoint == "" || b.authorization == "" {
		fmt.Fprintln(os.Stderr, "acp-mcp-bridge requires T3_ACP_MCP_ENDPOINT and T3_ACP_MCP_AUTHORIZATION.")
		return 2
	}
	b.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	replyError := func(id json.RawMessage, code int, msg string) {
		b.mu.Lock()
		defer b.mu.Unlock()
		_ = b.out.Encode(object{"jsonrpc": "2.0", "id": id, "error": object{"code": code, "message": msg}})
	}
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 65536), 32<<20)
	var pending sync.WaitGroup
	for in.Scan() {
		line := bytes.Clone(bytes.TrimSpace(in.Bytes()))
		if len(line) == 0 {
			continue
		}
		var msg struct {
			ID     json.RawMessage
			Method string
		}
		if json.Unmarshal(line, &msg) != nil {
			replyError(nil, -32700, "Parse error")
			continue
		}
		dispatch := func() {
			if err := b.forward(ctx, line); err != nil && len(msg.ID) > 0 {
				replyError(msg.ID, -32603, err.Error())
			}
		}
		if msg.Method == "initialize" || msg.Method == "notifications/initialized" {
			dispatch()
		} else {
			pending.Go(dispatch)
		}
	}
	pending.Wait()
	if err := in.Err(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}
