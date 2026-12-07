package server

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"
)

func (t *turn) openCodeInstructions(hasMCP bool) string {
	runtime := t.runtimeInstructions("OpenCode", rawString(t.selection, "model"), "")
	if hasMCP {
		return runtime + "\n\n" + orchestrationInstructions
	}
	return runtime
}

// The local server reaches this thread's MCP endpoint through loopback.
func (t *turn) openCodeMcp(ctx context.Context, client openCodeServer) (string, func()) {
	if !client.local {
		return "", func() {}
	}
	thread := rawString(t.thread, "id")
	sum := sha256.Sum256([]byte(thread))
	name := fmt.Sprintf("t3-code-%x", sum[:16])
	path := "/api/experimental/mcp/" + name + "?" + url.Values{"location[directory]": {t.cwd}}.Encode()
	token, release := t.s.threadMcpCredential(t.thread, rawString(t.selection, "instanceId"))
	body := object{"config": object{"type": "remote", "url": t.s.mcpEndpoint, "headers": object{"Authorization": "Bearer " + token}, "oauth": false}}
	register, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	method := http.MethodPut
	if client.legacy {
		method, path = http.MethodPost, "/mcp"
		body["name"] = name
	}
	if err := client.send(register, method, path, body, nil); err != nil {
		release()
		return "", func() {}
	}
	return name, func() {
		release()
		remove, done := context.WithTimeout(context.Background(), 5*time.Second)
		defer done()
		if client.legacy {
			_ = client.send(remove, http.MethodPost, "/mcp/"+name+"/disconnect", nil, nil)
		} else {
			_ = client.send(remove, http.MethodDelete, path, nil, nil)
		}
	}
}

func (t *turn) openCodePrompt(text string, local bool) (object, error) {
	parts, err := t.s.attachmentInput("opencode", outputPrompt(text, t.run["outputSchema"]), t.attachments)
	if err != nil {
		return nil, err
	}
	prompt := object{"text": strings.TrimSpace(rawString(parts[0], "text"))}
	if !local {
		return prompt, nil
	}
	var files []object
	for _, v := range t.attachments {
		a := asObject(v)
		if a["type"] != "image" || !nativeImageMIME(rawString(a, "mimeType")) {
			continue
		}
		rel := attachmentRelative(a)
		if rel == "" {
			continue
		}
		path := filepath.Join(t.s.attachmentDir(), rel)
		f, err := t.s.openAttachment(path)
		if err != nil {
			continue
		}
		f.Close()
		path = filepath.ToSlash(path)
		if !strings.HasPrefix(path, "/") {
			path = "/" + path
		}
		uri := url.URL{Scheme: "file", Path: path}
		files = append(files, object{"uri": uri.String(), "name": a["name"]})
	}
	if len(files) > 0 {
		prompt["files"] = files
	}
	return prompt, nil
}
