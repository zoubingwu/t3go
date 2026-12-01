package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

var versionEscapes = regexp.MustCompile("\x1b(?:\\[[0-?]*[ -/]*[@-~]|\\][^\x07\x1b]*(?:\x07|\x1b\\\\))")
var probeAuthError = regexp.MustCompile("(?i)authentication failed|not logged in|no oauth token|unauthorized")
var probeRateError = regexp.MustCompile("(?i)api rate limit|rate limit exceeded|secondary rate limit|too many requests|http 429")

type discoveryProbe struct{ kind, label, executable, hint string }

var discoveryTools = [...]discoveryProbe{
	{"git", "Git", "git", "Install Git from https://git-scm.com/downloads or with your package manager."},
	{"jj", "Jujutsu", "jj", "Install Jujutsu with `brew install jj` or from https://github.com/jj-vcs/jj."},
	{"github", "GitHub", "gh", "Install the GitHub command-line tool (`gh`) via https://cli.github.com/ or your package manager (for example `brew install gh`)."},
}

type discoveryOutput struct {
	stdout, stderr, detail, outcome string
	exit                            int
}

func discoveryText(o *cappedOutput) string {
	text := o.b.String()
	if o.truncated {
		text += "\n\n[truncated]"
	}
	return strings.ToValidUTF8(text, "\uFFFD")
}

func discoveryGHEnv() []string {
	env := os.Environ()
	// A headless gh must not start a private DBus daemon just to inspect its keyring.
	bus := os.Getenv("DBUS_SESSION_BUS_ADDRESS")
	if runtime.GOOS == "linux" && (bus == "" || bus == "autolaunch:") {
		dir := "/run/user/" + strconv.Itoa(os.Getuid())
		if _, err := os.Stat(dir + "/bus"); os.IsNotExist(err) {
			data, _ := os.ReadFile(dir + "/dbus-session")
			prefix := "DBUS_SESSION_BUS_ADDRESS="
			if line := strings.TrimRight(string(data), "\r\n"); !strings.HasPrefix(line, prefix) || len(line) == len(prefix) {
				env = append(env, "DBUS_SESSION_BUS_ADDRESS=disabled:")
			}
		}
	}
	return env
}

func (s *Server) runDiscoveryProbe(ctx context.Context, exe, operation string, args ...string) discoveryOutput {
	slots := []chan struct{}{vcsProcesses}
	if exe == "gh" {
		slots = []chan struct{}{nonGitProcesses, vcsProcesses}
	}
	for _, slot := range slots {
		select {
		case slot <- struct{}{}:
			defer func() { <-slot }()
		case <-ctx.Done():
			return discoveryOutput{detail: ctx.Err().Error()}
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Dir = s.Cwd
	if exe == "gh" {
		cmd.Env = discoveryGHEnv()
	}
	isolateWorktreeProcess(cmd)
	out, diag := cappedOutput{limit: 8000}, cappedOutput{limit: 8000}
	cmd.Stdout, cmd.Stderr = &out, &diag
	err := cmd.Run()
	result := discoveryOutput{stdout: discoveryText(&out), stderr: discoveryText(&diag)}
	where := " in source-control.discovery." + operation + ": " + exe + " (" + s.Cwd + ")"
	var exit *exec.ExitError
	switch {
	case err == nil:
	case ctx.Err() != nil:
		result.detail = "VCS process timed out" + where + " after 5000ms"
		result.outcome = "timed out after 5000ms"
	case errors.As(err, &exit):
		result.exit = exit.ExitCode()
		if operation == "auth" {
			break
		}
		detail := "Process exited with a non-zero status."
		if probeAuthError.MatchString(result.stderr) {
			detail = "Authentication failed."
		} else if probeRateError.MatchString(result.stderr) {
			detail = "API rate limit exceeded."
		}
		result.detail = fmt.Sprintf("VCS process failed%s exited with %d - %s", where, result.exit, detail)
		result.outcome = fmt.Sprintf("exited with status %d", result.exit)
	default:
		result.detail = "VCS process failed to spawn" + where
		result.outcome = "failed"
	}
	return result
}

func discoveryOption(s string) object {
	if s = strings.TrimSpace(s); s != "" {
		return option(s)
	}
	return option(nil)
}
func discoveryAuth(status, account, host, detail string) object {
	return object{"status": status, "account": discoveryOption(account), "host": discoveryOption(host), "detail": discoveryOption(detail)}
}
func (s *Server) discoverTool(ctx context.Context, p discoveryProbe) object {
	item := object{"kind": p.kind, "label": p.label, "executable": p.executable, "status": "missing", "version": option(nil), "detail": option(nil), "installHint": p.hint}
	if p.kind != "github" {
		item["implemented"] = p.kind == "git"
	}
	if _, err := exec.LookPath(p.executable); err == nil {
		res := s.runDiscoveryProbe(ctx, p.executable, "probe", "--version")
		if res.detail == "" {
			item["status"] = "available"
			for line := range strings.SplitSeq(versionEscapes.ReplaceAllString(res.stdout+"\n"+res.stderr, ""), "\n") {
				if strings.TrimSpace(line) != "" {
					item["version"] = discoveryOption(line)
					break
				}
			}
		} else {
			item["detail"] = discoveryOption(res.detail)
			item["installHint"] = fmt.Sprintf("`%s --version` %s. Check the `%s` that the server's PATH resolves.", p.executable, res.outcome, p.executable)
		}
	}
	if p.kind == "github" {
		s.discoverGitHub(ctx, item)
	}
	return item
}

func (s *Server) discoverSourceControl(ctx context.Context) object {
	s.refreshDiscoveryEnv(ctx)
	var results [len(discoveryTools)]object
	done := make(chan int, len(results))
	for i, p := range discoveryTools {
		go func() { results[i] = s.discoverTool(ctx, p); done <- i }()
	}
	for range results {
		<-done
	}
	return object{"versionControlSystems": results[:2], "sourceControlProviders": results[2:]}
}
