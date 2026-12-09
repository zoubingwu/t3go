package server

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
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

type openCodeTools struct {
	builtIn                 string
	servers, disabledSkills []string
}

func (t *turn) openCodeMcp(ctx context.Context, client openCodeServer, token string, configs object, disabled []string) (openCodeTools, func()) {
	tools := openCodeTools{disabledSkills: disabled}
	if !client.local {
		return tools, func() {}
	}
	sum := sha256.Sum256([]byte(rawString(t.thread, "id")))
	var cleanups []func(context.Context)
	register := func(name string, config object) bool {
		endpoint := "/api/experimental/mcp/" + url.PathEscape(name) + "?" + url.Values{"location[directory]": {t.cwd}}.Encode()
		method := http.MethodPut
		input := object{"config": config}
		if client.legacy {
			method, endpoint = http.MethodPost, "/mcp"
			input["name"] = name
		}
		bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := client.send(bounded, method, endpoint, input, nil); err != nil {
			return false
		}
		cleanups = append(cleanups, func(clean context.Context) {
			if client.legacy {
				_ = client.send(clean, http.MethodPost, "/mcp/"+url.PathEscape(name)+"/disconnect", nil, nil)
			} else {
				_ = client.send(clean, http.MethodDelete, endpoint, nil, nil)
			}
		})
		return true
	}
	name := fmt.Sprintf("t3-code-%x", sum[:16])
	if register(name, object{"type": "remote", "url": t.s.mcpEndpoint, "headers": object{"Authorization": "Bearer " + token}, "oauth": false}) {
		tools.builtIn = name
	}
	for _, name := range slices.Sorted(maps.Keys(configs)) {
		c := asObject(configs[name])
		config := object{"type": "remote", "url": c["url"], "headers": c["headers"]}
		if c["type"] == "stdio" {
			config = object{"type": "local", "command": append([]any{c["command"]}, arrayField(c, "args")...), "environment": c["env"]}
		}
		if !client.legacy {
			name = fmt.Sprintf("t3u-%x-%s", sum[:4], name)
		}
		if register(name, config) {
			tools.servers = append(tools.servers, name)
		}
	}
	return tools, func() {
		clean, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		for _, f := range cleanups {
			f(clean)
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
