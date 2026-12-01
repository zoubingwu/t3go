package server

import (
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
)

type terminalProcess struct {
	io.ReadWriteCloser
	shell   string
	pid     int
	resize  func(int, int) error
	wait    func() (int, int)
	kill    func()
	writeMu sync.Mutex
}

func terminalEnvironment(vars map[string]string, thread, version string) []string {
	env := map[string]string{}
	for _, entry := range os.Environ() {
		key, value, _ := strings.Cut(entry, "=")
		name := strings.ToUpper(key)
		if strings.HasPrefix(name, "T3CODE_") || strings.HasPrefix(name, "VITE_") {
			continue
		}
		switch name {
		case "PORT", "ELECTRON_RENDERER_PORT", "ELECTRON_RUN_AS_NODE", "TMUX", "TMUX_PANE", "STY", "WINDOW", "ZELLIJ", "ZELLIJ_SESSION_NAME", "ZELLIJ_PANE_ID":
			continue
		}
		env[key] = value
	}
	env["TERM_PROGRAM"] = "t3code"
	env["TERM_PROGRAM_VERSION"] = version
	applyProviderVariables(env, vars)
	if env["COLORTERM"] == "" {
		if _, override := vars["COLORTERM"]; !override {
			env["COLORTERM"] = "truecolor"
		}
	}
	env["T3CODE_THREAD_ID"] = thread
	if runtime.GOOS != "windows" || env["TERM"] == "" {
		env["TERM"] = "xterm-256color"
	}
	if features := env["fish_features"]; !strings.Contains(features, "query-term") {
		env["fish_features"] = strings.TrimPrefix(features+",no-query-term", ",")
	}
	stripTerminalAppImage(env)
	return processEntries(env)
}

func applyProviderVariables(env, vars map[string]string) {
	for key, value := range vars {
		actual := key
		if runtime.GOOS == "windows" {
			actual = strings.ToUpper(key)
			for k := range env {
				if strings.EqualFold(k, key) {
					delete(env, k)
				}
			}
		}
		switch strings.ToUpper(key) {
		case "CODEX_HOME", "CLAUDE_CONFIG_DIR", "GROK_HOME":
			if runtime.GOOS == "windows" || strings.ToUpper(key) == key {
				value = expandHome(value)
			}
		}
		env[actual] = value
	}
}

func processEntries(env map[string]string) []string {
	entries := make([]string, 0, len(env))
	for _, k := range slices.Sorted(maps.Keys(env)) {
		entries = append(entries, k+"="+env[k])
	}
	return entries
}
func launchTerminal(cwd, thread, version string, vars map[string]string, grid terminalGrid) (*terminalProcess, error) {
	configured, ok := vars["T3CODE_TERMINAL_SHELL"]
	if !ok {
		configured = os.Getenv("T3CODE_TERMINAL_SHELL")
	}
	names := []string{strings.TrimSpace(configured)}
	if runtime.GOOS == "windows" {
		names = append(names, "pwsh.exe", filepath.Join(os.Getenv("SystemRoot"), "System32", "WindowsPowerShell", "v1.0", "powershell.exe"), "powershell.exe", os.Getenv("ComSpec"), "cmd.exe")
	} else {
		shell := os.Getenv("SHELL")
		if shell == "" {
			shell = "bash"
		}
		names = append(names, shell, "/bin/zsh", "/bin/bash", "/bin/sh", "zsh", "bash", "sh")
	}
	env := terminalEnvironment(vars, thread, version)
	search := ""
	for _, entry := range env {
		if v, ok := strings.CutPrefix(entry, "PATH="); ok {
			search = v
			break
		}
	}
	var last error
	for _, name := range names {
		if name == "" {
			continue
		}
		path := ""
		if runtime.GOOS == "windows" {
			var err error
			path, err = exec.LookPath(name)
			if err != nil {
				last = err
				continue
			}
		} else {
			var ok bool
			path, ok = terminalShellPath(name, cwd, search)
			if !ok {
				last = exec.ErrNotFound
				continue
			}
		}
		var args []string
		switch strings.ToLower(filepath.Base(path)) {
		case "zsh":
			args = []string{"-o", "nopromptsp"}
		case "bash", "bash.exe":
			if runtime.GOOS == "darwin" {
				args = []string{"-l"}
			} else if runtime.GOOS == "windows" {
				args = []string{"--login", "-i"}
			}
		case "pwsh.exe", "powershell.exe":
			args = []string{"-NoLogo", "-NoExit", "-Command", "[Console]::OutputEncoding = $OutputEncoding = [System.Text.UTF8Encoding]::new()"}
		}
		proc, e := startNativeTerminal(path, args, cwd, env, grid)
		if e == nil {
			return proc, nil
		}
		last = e
	}
	return nil, last
}

func executableTerminalFile(path string) bool {
	v, e := os.Stat(path)
	return e == nil && v.Mode().IsRegular() && v.Mode().Perm()&0111 != 0
}
