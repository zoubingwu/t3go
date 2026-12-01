package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"
)

const mcpPushHooksSkipped = "The repository's push hooks were not run, because this client cannot ask a person to approve them."
const mcpPushHooksUnconfirmed = "T3 Code has no approval from the person for this repository's push hooks. Nothing was pushed and no PR was opened. Call again to ask."
const mcpPushHooksDeclined = "The person declined to run this repository's push hooks. Nothing was pushed and no PR was opened."

type pullPushHooks struct {
	named           []object
	runnable        []string
	digest          string
	files, commands []string
	off             [][2]string
}

type pullConfiguredHook struct {
	command  string
	events   []string
	disabled bool
}

func readPullPushHooks(ctx context.Context, cwd string) (pullPushHooks, error) {
	var h pullPushHooks
	h.off = [][2]string{{"core.hooksPath", "/dev/null"}}
	path := gitRun(ctx, cwd, 5*time.Second, "rev-parse", "--git-path", "hooks")
	if path.code != 0 || path.outputClipped {
		return h, errors.New("could not locate git hooks")
	}
	dir := strings.TrimRight(path.stdout, "\r\n")
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(cwd, dir)
	}
	var parts []string
	seen := map[string]bool{}
	file := func(p string, runnable bool) (string, error) {
		info, err := os.Stat(p)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		if !info.Mode().IsRegular() || runnable && runtime.GOOS != "windows" && info.Mode()&0111 == 0 {
			return "", nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return "", err
		}
		if !seen[p] {
			seen[p] = true
			sum := sha256.Sum256(b)
			parts = append(parts, p+"\x00"+hex.EncodeToString(sum[:]))
			h.files = append(h.files, p)
		}
		return strings.TrimSpace(strings.ReplaceAll(string(b), "\r\n", "\n")), nil
	}
	events := []string{"pre-push", "reference-transaction"}
	for _, name := range events {
		content, err := file(filepath.Join(dir, name), true)
		if err != nil {
			return h, err
		}
		hookPath := filepath.Join(dir, name)
		if seen[hookPath] {
			h.runnable = append(h.runnable, hookPath)
		}
		if content == `#!/usr/bin/env sh
. "$(dirname "$0")/h"` {
			for _, extra := range []string{filepath.Join(dir, "h"), filepath.Join(filepath.Dir(dir), name)} {
				if _, err := file(extra, false); err != nil {
					return h, err
				}
			}
		}
	}
	// A push reads repository configuration even when GIT_CONFIG redirects "git config".
	out := gitExec(ctx, cwd, 5*time.Second, gitOptions{limit: 16 << 20, unsetEnv: []string{"GIT_CONFIG"}}, "config", "--includes", "--null", "--get-regexp", `^hook\..+\.(command|event|enabled)$`)
	if out.outputClipped || out.code != 0 && !(out.code == 1 && out.stdout == "") {
		return h, errors.New("could not read configured hooks")
	}
	defs := map[string]*pullConfiguredHook{}
	var names []string
	for rec := range strings.SplitSeq(strings.TrimSuffix(out.stdout, "\x00"), "\x00") {
		if rec == "" {
			continue
		}
		key, v, has := strings.Cut(rec, "\n")
		i := strings.LastIndexByte(key, '.')
		if i <= 5 {
			return h, errors.New("invalid hook configuration")
		}
		name := key[5:i]
		if defs[name] == nil {
			defs[name] = &pullConfiguredHook{}
			names = append(names, name)
		}
		d := defs[name]
		switch key[i+1:] {
		case "command":
			d.command = v
		case "enabled":
			d.disabled = has && slices.Contains([]string{"false", "off", "no", "0", ""}, strings.ToLower(v))
		case "event":
			if !has {
				d.events = append(d.events, "pre-push")
			} else if v == "" {
				d.events = nil
			} else {
				d.events = append(d.events, v)
			}
		}
	}
	for _, name := range names {
		d := defs[name]
		if d.command == "" && len(d.events) == 0 {
			continue
		}
		h.off = append(h.off, [2]string{"hook." + name + ".enabled", "false"})
		var on []string
		for _, event := range events {
			if !d.disabled && slices.Contains(d.events, event) {
				on = append(on, event)
			}
		}
		if len(on) > 0 {
			parts = append(parts, strings.Join([]string{"hook", name, d.command, strings.Join(on, ",")}, "\x00"))
			h.named = append(h.named, object{"name": name, "command": d.command})
			h.commands = append(h.commands, name+" ("+jsJSON(d.command)+")")
		}
	}
	if len(parts) > 0 {
		sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
		h.digest = hex.EncodeToString(sum[:])
	}
	return h, nil
}

func (h pullPushHooks) request(registry *mcpThreadRegistry, thread, cwd, branch string, count int) object {
	files := make([]string, len(h.files))
	for i, file := range h.files {
		files[i] = strings.TrimPrefix(file, cwd+string(filepath.Separator))
	}
	var groups []string
	group := func(one, many string, items []string) {
		switch n := len(items); n {
		case 0:
		case 1:
			groups = append(groups, one+" "+items[0])
		default:
			groups = append(groups, many+" "+strings.Join(items[:n-1], ", ")+" and "+items[n-1])
		}
	}
	group("hook file", "hook files", files)
	group("configured hook", "configured hooks", h.commands)
	msg := fmt.Sprintf("Push %s and run this repository's %s (contents %s)?", branch, strings.Join(groups, " and its "), h.digest[:8])
	req := object{"mode": "form", "message": msg, "requestedSchema": object{"type": "object", "properties": object{}}}
	commands := h.named
	if commands == nil {
		commands = []object{}
	}
	state := registry.askHook(thread, fmt.Sprintf("%s %d", h.digest, count), msg, object{"branch": branch, "files": files, "commands": commands})
	return object{"resultType": "input_required", "inputRequests": object{"push-hooks": object{"method": "elicitation/create", "params": req}}, "requestState": state}
}

// Only the two hook events named in a push approval may run during that push.
func (h pullPushHooks) approvedConfig(ctx context.Context, stateDir string) ([][2]string, func(), error) {
	parent := filepath.Join(stateDir, "push-hooks")
	const prepare = "Could not prepare the approved push hooks. Nothing was pushed."
	if err := os.MkdirAll(parent, 0700); err != nil {
		return nil, nil, errors.New(prepare)
	}
	dir, err := os.MkdirTemp(parent, "push-")
	if err != nil {
		return nil, nil, errors.New(prepare)
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	for _, file := range h.runnable {
		path := strings.ReplaceAll(filepath.ToSlash(file), "'", "'\\''")
		script := "#!/bin/sh\nexec '" + path + "' \"$@\"\n"
		if err := os.WriteFile(filepath.Join(dir, filepath.Base(file)), []byte(script), 0700); err != nil {
			cleanup()
			return nil, nil, errors.New(prepare)
		}
	}
	if runtime.GOOS != "windows" {
		probe := filepath.Join(dir, "started")
		probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		err := os.WriteFile(probe, []byte("#!/bin/sh\nexit 0\n"), 0700)
		if err == nil {
			command := exec.CommandContext(probeCtx, probe)
			command.Dir = dir
			command.Env = []string{}
			err = command.Run()
		}
		if err != nil || os.Remove(probe) != nil {
			cleanup()
			return nil, nil, errors.New("Could not start the repository's push hooks from the server's state directory. Nothing was pushed.")
		}
	}
	config := slices.Clone(h.off)
	config[0] = [2]string{"core.hooksPath", dir}
	for _, row := range h.named {
		key := "hook." + str(row, "name")
		config = append(config, [2]string{key + ".enabled", "true"}, [2]string{key + ".command", rawString(row, "command")})
	}
	return config, cleanup, nil
}
