package main

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/spf13/pflag"
	"t3go/internal/document"
	"t3go/internal/server"
)

//go:embed VERSION
var version string

//go:embed UPSTREAM_VERSION
var upstreamVersion string

func env(name, fallback string) string {
	if s := os.Getenv(name); s != "" {
		return s
	}
	return fallback
}
func truth(key string) bool { b, _ := strconv.ParseBool(os.Getenv(key)); return b }

// Group handlers share the root log level even when it precedes the command name.
func dispatchArgs(args []string) []string {
	rest := args
	for len(rest) > 0 {
		switch {
		case strings.HasPrefix(rest[0], "--log-level="):
			rest = rest[1:]
		case rest[0] == "--log-level" && len(rest) > 1 && !strings.HasPrefix(rest[1], "-"):
			rest = rest[2:]
		default:
			if len(rest) < len(args) && slices.Contains([]string{"auth", "doctor", "environment", "help", "pair", "policy", "project", "service", "status", "theme", "thread", "trace", "up", "update", "workflow"}, rest[0]) {
				return slices.Concat(rest[:1], args[:len(args)-len(rest)], rest[1:])
			}
			return args
		}
	}
	return args
}

func run(ctx context.Context, args []string) error {
	if len(args) > 0 && args[0] == "__service-launcher" {
		return server.ServiceLauncher(ctx, args[1:])
	}
	if len(args) > 0 && args[0] == "__managed-chatgpt-token" {
		return server.ManagedChatTokenCLI(ctx, args[1:], os.Stdout)
	}
	args = dispatchArgs(args)
	if len(args) > 0 && slices.Contains([]string{"connect", "app", "browser", "feedback", "install", "uninstall", "triage"}, args[0]) {
		return fmt.Errorf("unknown t3go command %q (use ./%s for a directory)", args[0], args[0])
	}
	home, e := os.UserHomeDir()
	if e != nil {
		return e
	}
	cwd, e := os.Getwd()
	if e != nil {
		return e
	}
	if len(args) > 0 && args[0] == "service" {
		return server.ServiceCLI(ctx, args[1:], strings.TrimSpace(version))
	}
	if len(args) > 0 && args[0] == "update" {
		return server.UpdateCLI(ctx, args, strings.TrimSpace(version))
	}
	if len(args) > 0 && args[0] == "up" {
		return server.UpCLI(ctx, args, strings.TrimSpace(version))
	}
	if len(args) > 0 && args[0] == "status" {
		return server.StatusCLI(ctx, args, strings.TrimSpace(version))
	}
	if len(args) > 0 && args[0] == "environment" {
		return server.EnvironmentCLI(ctx, args[1:], strings.TrimSpace(version))
	}
	if len(args) > 0 && args[0] == "project" {
		return server.ProjectCLI(ctx, args[1:], strings.TrimSpace(version))
	}
	if len(args) > 0 && args[0] == "workflow" {
		return server.WorkflowCLI(ctx, args[1:], strings.TrimSpace(version))
	}
	if len(args) > 0 && args[0] == "thread" {
		return server.ThreadCLI(ctx, args[1:], strings.TrimSpace(version))
	}
	if len(args) > 0 && args[0] == "auth" {
		return server.AuthCLI(ctx, args[1:], strings.TrimSpace(version))
	}
	if len(args) != 0 && args[0] == "doctor" {
		return server.DoctorCLI(ctx, args[1:], strings.TrimSpace(version))
	}
	if len(args) != 0 && args[0] == "policy" {
		return server.PolicyCLI(args[1:], strings.TrimSpace(version))
	}
	if len(args) != 0 && args[0] == "trace" {
		return server.TraceCLI(args[1:], strings.TrimSpace(version))
	}
	if len(args) != 0 && args[0] == "theme" {
		return server.ThemeCLI(args[1:], strings.TrimSpace(version))
	}
	if handled, err := server.StartupCLIInfo(args, strings.TrimSpace(version)); handled {
		return err
	}
	if len(args) != 0 && args[0] == "pair" {
		return server.PairCLI(ctx, cwd, env("T3CODE_HOME", filepath.Join(home, ".t3")), args[1:], strings.TrimSpace(version))
	}
	cli := pflag.NewFlagSet("t3go", pflag.ContinueOnError)
	c := server.Config{Version: strings.TrimSpace(version), UpstreamVersion: strings.TrimSpace(upstreamVersion), Cwd: cwd}
	cli.StringVar(&c.Base, "base-dir", env("T3CODE_HOME", filepath.Join(home, ".t3")), "T3 Code data directory")
	cli.StringVar(&c.Host, "host", env("T3CODE_HOST", "127.0.0.1"), "HTTP/WebSocket bind address")
	port, e := strconv.Atoi(env("T3CODE_PORT", "3773"))
	if e != nil {
		return e
	}
	cli.IntVar(&c.Port, "port", port, "HTTP/WebSocket port")
	cli.StringVar(&c.Mode, "mode", env("T3CODE_MODE", "web"), "web or desktop")
	cli.StringVar(&c.DevURL, "dev-url", os.Getenv("VITE_DEV_SERVER_URL"), "development web URL")
	cli.BoolVar(&c.TailscaleServe, "tailscale-serve", truth("T3CODE_TAILSCALE_SERVE"), "publish this server with Tailscale Serve")
	tailPort, e := strconv.Atoi(env("T3CODE_TAILSCALE_SERVE_PORT", "443"))
	if e != nil {
		return e
	}
	cli.IntVar(&c.TailscalePort, "tailscale-serve-port", tailPort, "Tailscale Serve HTTPS port")
	bootstrapFD := cli.Int("bootstrap-fd", -1, "desktop bootstrap file descriptor")
	noBrowser := cli.Bool("no-browser", truth("T3CODE_NO_BROWSER"), "disable browser opening")
	bootstrap := cli.Bool("auto-bootstrap-project-from-cwd", truth("T3CODE_AUTO_BOOTSTRAP_PROJECT_FROM_CWD"), "add current project on startup")
	lan := cli.Bool("lan", truth("T3CODE_LAN"), "listen on the local network")
	cli.BoolFunc("no-lan", "disable local network access", func(_ string) error { return cli.Set("lan", "false") })
	// A root option placed before "project" belongs to the parent. Preserve
	// its token as an unrecognized group option instead of applying a mutation
	// using a data directory the released CLI would reject.
	var parentOptions []string
	for i := 0; i < len(args); i++ {
		word := args[i]
		if word == "project" {
			return server.ProjectCLI(ctx, slices.Concat(parentOptions, args[i+1:]), c.Version)
		}
		if !strings.HasPrefix(word, "--") || word == "--" {
			break
		}
		name, _, assigned := strings.Cut(word[2:], "=")
		f := cli.Lookup(name)
		if f == nil {
			break
		}
		if !assigned && f.NoOptDefVal == "" {
			if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") {
				break
			}
			i++
			word += "=" + args[i]
		}
		parentOptions = append(parentOptions, word)
	}
	if e = cli.Parse(args); e != nil {
		return e
	}
	cmd := cli.Args()
	if *lan && !cli.Changed("host") && os.Getenv("T3CODE_HOST") == "" {
		c.Host = "0.0.0.0"
		c.PrivateNetworkOnly = true
	}
	if cli.Changed("port") && (c.Port < 1 || c.Port > 65535) {
		return fmt.Errorf("Invalid value for flag --port: %q. Expected: Schema validation failed: Expected a value between 1 and 65535", strconv.Itoa(c.Port))
	}
	c.ExplicitBase = cli.Changed("base-dir") || strings.TrimSpace(os.Getenv("T3CODE_HOME")) != ""
	if !cli.Changed("bootstrap-fd") && os.Getenv("T3CODE_BOOTSTRAP_FD") != "" {
		*bootstrapFD, e = strconv.Atoi(os.Getenv("T3CODE_BOOTSTRAP_FD"))
		if e != nil {
			return e
		}
	}
	if len(cmd) == 0 || cmd[0] == "serve" || len(cmd) == 1 {
		c.Desktop, e = server.ReadDesktopBootstrap(ctx, *bootstrapFD)
		if e != nil {
			return e
		}
	}
	if b := c.Desktop; b != nil {
		if !cli.Changed("tailscale-serve") && os.Getenv("T3CODE_TAILSCALE_SERVE") == "" && b.TailscaleServeEnabled != nil {
			c.TailscaleServe = *b.TailscaleServeEnabled
		}
		if !cli.Changed("tailscale-serve-port") && os.Getenv("T3CODE_TAILSCALE_SERVE_PORT") == "" && b.TailscaleServePort != nil {
			c.TailscalePort = *b.TailscaleServePort
		}
		if !c.ExplicitBase && b.T3Home != nil {
			c.Base = *b.T3Home
		}
		if !cli.Changed("mode") && os.Getenv("T3CODE_MODE") == "" {
			c.Mode = b.Mode
		}
		if !cli.Changed("host") && os.Getenv("T3CODE_HOST") == "" {
			c.Host = *b.Host
		}
		if !cli.Changed("port") && os.Getenv("T3CODE_PORT") == "" {
			c.Port = *b.Port
		}
		if !cli.Changed("no-browser") && os.Getenv("T3CODE_NO_BROWSER") == "" {
			*noBrowser = *b.NoBrowser
		}
	}
	c.Base, e = filepath.Abs(c.Base)
	if e != nil {
		return e
	}
	if e = c.LoadManagedPolicy(); e != nil {
		return e
	}
	if len(cmd) > 0 && cmd[0] == "pair" {
		return server.PairCLI(ctx, cwd, c.Base, append([]string{"--base-dir", c.Base}, cmd[1:]...), c.Version)
	}
	headless := len(cmd) > 0 && cmd[0] == "serve"
	c.Headless = headless
	if headless {
		cmd = cmd[1:]
	}
	if len(cmd) > 1 {
		return errors.New("expected at most one working directory")
	}
	if len(cmd) == 1 {
		c.Cwd, e = filepath.Abs(cmd[0])
		if e != nil {
			return e
		}
		st, err := os.Stat(c.Cwd)
		if err != nil {
			return err
		}
		if !st.IsDir() {
			return errors.New("expected a directory")
		}
	}
	if c.Mode != "web" && c.Mode != "desktop" {
		return fmt.Errorf("invalid mode %q", c.Mode)
	}
	if c.Port < 0 || c.Port > 65535 {
		return fmt.Errorf("invalid port %d", c.Port)
	}
	if c.TailscalePort < 1 || c.TailscalePort > 65535 {
		return fmt.Errorf("invalid Tailscale Serve port %d", c.TailscalePort)
	}
	c.Browser = !headless && !*noBrowser
	c.Bootstrap = *bootstrap
	if !cli.Changed("auto-bootstrap-project-from-cwd") && os.Getenv("T3CODE_AUTO_BOOTSTRAP_PROJECT_FROM_CWD") == "" {
		c.Bootstrap = !headless && c.Mode == "web"
	}
	c.AutoPort = !cli.Changed("port") && os.Getenv("T3CODE_PORT") == "" && c.Mode == "web"
	return server.Serve(ctx, c)
}
func main() {
	if len(os.Args) > 1 && os.Args[1] == "__document-text" {
		if len(os.Args) < 4 {
			os.Exit(2)
		}
		text, err := document.Extract(os.Args[2], os.Args[3])
		if errors.Is(err, document.ErrRejected) {
			os.Exit(2)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Print(text)
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if len(os.Args) > 1 && os.Args[1] == "acp-mcp-bridge" {
		os.Exit(server.ACPBridgeCLI(ctx))
	}
	if e := run(ctx, os.Args[1:]); e != nil {
		if server.ReportClientPolicyError(e) {
			os.Exit(1)
		}
		if server.ReportPolicyError(e) {
			os.Exit(77)
		}
		if !errors.Is(e, server.ErrCLIReported) {
			fmt.Fprintln(os.Stderr, e)
		}
		if errors.Is(e, server.ErrThreadNeedsInput) {
			os.Exit(2)
		}
		if errors.Is(e, server.ErrOwned) {
			os.Exit(78)
		}
		os.Exit(1)
	}
}
