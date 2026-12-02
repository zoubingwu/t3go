package server

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

type discoveryEnv struct {
	mu      sync.Mutex
	expires time.Time
	loading chan struct{}
}

type featureFlags struct {
	githubAppClientID string
	secretProviders   bool
}

func readFeatureFlags() featureFlags {
	values := map[string]string{}
	for _, pair := range strings.Split(os.Getenv("T3CODE_FEATURE_FLAGS"), ",") {
		name, v, hasValue := strings.Cut(pair, "=")
		if !hasValue {
			v = "true"
		}
		values[strings.TrimSpace(name)] = strings.TrimSpace(v)
	}
	flags := featureFlags{githubAppClientID: values["github_app_client_id"]}
	for _, key := range []string{"secret_providers", "tanstack_source"} {
		v, ok := values[key]
		if !ok {
			continue
		}
		switch v {
		case "true", "yes", "on", "1", "y":
			if key == "secret_providers" {
				flags.secretProviders = true
			}
		case "false", "no", "off", "0", "n":
		default:
			return featureFlags{}
		}
	}
	return flags
}

func (s *Server) refreshDiscoveryEnv(ctx context.Context) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		return
	}
	cache := &s.discoveryEnv
	cache.mu.Lock()
	if time.Now().Before(cache.expires) {
		cache.mu.Unlock()
		return
	}
	wait := cache.loading
	if wait == nil {
		wait = make(chan struct{})
		cache.loading = wait
		go func() {
			captureDiscoveryEnv(s.ctx)
			cache.mu.Lock()
			defer cache.mu.Unlock()
			cache.expires = time.Now().Add(10 * time.Second)
			cache.loading = nil
			close(wait)
		}()
	}
	cache.mu.Unlock()
	select {
	case <-wait:
	case <-ctx.Done():
	}
}

var discoveryEnvNames = []string{"PATH", "__MISE_DIFF", "FNM_MULTISHELL_PATH", "JAVA_HOME", "T3CODE_FEATURE_FLAGS"}

func captureDiscoveryEnv(ctx context.Context) {
	shell := strings.TrimSpace(os.Getenv("SHELL"))
	if shell == "" {
		shell = "/bin/bash"
		if runtime.GOOS == "darwin" {
			shell = "/bin/zsh"
		}
	}
	var parts []string
	for _, name := range discoveryEnvNames {
		start, end := "__T3CODE_ENV_"+name+"_START__", "__T3CODE_ENV_"+name+"_END__"
		parts = append(parts, "printf '%s\\n' '"+start+"'; /usr/bin/printenv "+name+"; printf '%s\\n' '"+end+"'")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, shell, "-ilc", strings.Join(parts, "; "))
	isolateWorktreeProcess(cmd)
	out := cappedOutput{limit: 1 << 20}
	cmd.Stdout = &out
	if cmd.Run() != nil {
		return
	}
	values := map[string]string{}
	for _, name := range discoveryEnvNames {
		start, end := "__T3CODE_ENV_"+name+"_START__", "__T3CODE_ENV_"+name+"_END__"
		_, tail, found := strings.Cut(out.b.String(), start)
		if found {
			if v, _, ok := strings.Cut(tail, end); ok {
				v = strings.TrimPrefix(strings.TrimPrefix(v, "\r"), "\n")
				values[name] = strings.TrimSuffix(strings.TrimSuffix(v, "\n"), "\r")
			}
		}
	}
	if values["PATH"] == "" {
		return
	}
	seen := map[string]bool{}
	var dirs []string
	old, fresh := os.Getenv("FNM_MULTISHELL_PATH"), values["FNM_MULTISHELL_PATH"]
	for _, dir := range filepath.SplitList(values["PATH"] + ":" + os.Getenv("PATH")) {
		if old != "" && fresh != "" && old != fresh && (dir == old || strings.HasPrefix(dir, old+"/")) {
			continue
		}
		if dir != "" && !seen[dir] {
			dirs = append(dirs, dir)
			seen[dir] = true
		}
	}
	if len(dirs) > 0 {
		_ = os.Setenv("PATH", strings.Join(dirs, ":"))
	}
	for _, name := range discoveryEnvNames[1:] {
		if values[name] == "" {
			continue
		}
		if name == "JAVA_HOME" && os.Getenv(name) != "" {
			continue
		}
		if name == "T3CODE_FEATURE_FLAGS" {
			if _, ok := os.LookupEnv(name); ok {
				continue
			}
		}
		_ = os.Setenv(name, values[name])
	}
}
