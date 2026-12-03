package server

import (
	"cmp"
	"context"
	"errors"
	"os/exec"
	"slices"
	"strings"
	"t3go/internal/codex"
	"time"
)

func (s *Server) museCommand(ctx context.Context, entry object, cwd string, args []string) (*exec.Cmd, error) {
	cmd, err := s.nativeProviderCommand(ctx, entry, cwd, "muse", args...)
	if err != nil {
		return nil, err
	}
	env := map[string]string{"MUSE_NO_AUTO_UPDATE": "1"}
	if err = setInstanceEnvironment(env, entry); err != nil {
		return nil, err
	}
	cmd.Env = slices.DeleteFunc(cmd.Env, func(s string) bool {
		k, _, _ := strings.Cut(s, "=")
		return strings.EqualFold(k, "META_API_KEY") || strings.EqualFold(k, "MUSE_NO_AUTO_UPDATE")
	})
	cmd.Env = append(cmd.Env, processEntries(env)...)
	return cmd, nil
}

func (s *Server) openMuse(ctx context.Context, entry object, cwd string, args []string, mcp bool) (*codex.Client, object, error) {
	cmd, err := s.museCommand(ctx, entry, cwd, args)
	if err != nil {
		return nil, nil, err
	}
	cli, err := codex.StartStdio(cmd, true)
	if err != nil {
		return nil, nil, err
	}
	caps := []string{}
	if mcp {
		caps = append(caps, "sessionMcp")
	}
	result, err := cli.Call("initialize", object{"clientInfo": object{"name": "t3_code", "title": "T3 Code", "version": "1"}, "capabilities": object{"requestedCapabilities": caps}})
	schema := asObject(result["schema"])
	if err == nil && (schema["version"] != float64(1) || rawString(schema, "fingerprint") == "") {
		err = errors.New("unsupported Muse MSP schema")
	}
	if err == nil {
		err = cli.Notify("initialized", nil)
	}
	if err != nil {
		cli.Close()
		return nil, nil, err
	}
	return cli, result, nil
}

func (s *Server) probeMuse(ctx context.Context, entry, row object) {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	row["status"] = "error"
	cmd, err := s.museCommand(ctx, entry, s.Cwd, []string{"--version"})
	if err != nil {
		row["message"] = "Muse Code CLI was not found. Install Muse Code and run muse login on this server."
		return
	}
	out, err := cmd.Output()
	if err != nil {
		row["message"] = "Muse Code CLI failed to report its version."
		return
	}
	row["installed"] = true
	for _, f := range strings.Fields(string(out)) {
		if v := strings.TrimPrefix(f, "v"); len(v) > 0 && v[0] >= '0' && v[0] <= '9' {
			row["version"] = v
			break
		}
	}
	cli, _, err := s.openMuse(ctx, entry, s.Cwd, []string{"serve", "--disable-shell", "--disable-write", "--no-session-log"}, false)
	if err == nil {
		defer cli.Close()
		var res object
		res, err = cli.Call("model/list", object{})
		if err == nil && res["providerId"] == "meta" {
			models := []object{}
			seen := map[string]bool{}
			for _, m := range providerRows(res["models"]) {
				id := rawString(m, "modelId")
				if id == "" || seen[id] || m["providerId"] != "meta" {
					continue
				}
				seen[id] = true
				models = append(models, object{"slug": id, "name": cmp.Or(rawString(m, "displayLabel"), id), "isDefault": m["isDefault"] == true, "isCustom": false, "capabilities": museModelCapabilities(m)})
			}
			row["models"] = models
			row["auth"] = object{"status": "unknown"}
			if len(models) == 0 {
				row["status"], row["message"] = "warning", "Muse Code returned no models. Run muse login on this server."
			} else {
				row["status"] = "ready"
				delete(row, "message")
			}
			return
		}
	}
	row["message"] = "Muse Code could not read its model catalog. Check the installation and run muse login."
}

func museModelCapabilities(m object) object {
	opts := []object{}
	preferred := rawString(m, "defaultReasoningEffort")
	vs, ok := m["variants"].([]any)
	if !ok {
		vs = []any{"low", "medium", "high", "xhigh", "max"}
		preferred = "high"
	}
	for _, v := range vs {
		tier, _ := v.(string)
		if tier != "" {
			opts = append(opts, object{"id": tier, "label": tier})
		}
	}
	descriptors := []object{}
	if len(opts) > 0 {
		if !slices.ContainsFunc(opts, func(o object) bool { return o["id"] == preferred }) {
			preferred = rawString(opts[0], "id")
		}
		for _, o := range opts {
			if o["id"] == preferred {
				o["isDefault"] = true
			}
		}
		descriptors = append(descriptors, object{"id": "reasoningEffort", "label": "Reasoning", "type": "select", "options": opts, "currentValue": preferred})
	}
	return object{"optionDescriptors": descriptors}
}
