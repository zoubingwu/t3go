package main

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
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
func run(ctx context.Context, args []string) error {
	home, e := os.UserHomeDir()
	if e != nil {
		return e
	}
	cwd, e := os.Getwd()
	if e != nil {
		return e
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
	if len(args) != 0 && args[0] == "pair" {
		return server.PairCLI(ctx, cwd, env("T3CODE_HOME", filepath.Join(home, ".t3")), args[1:])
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
	title := cli.String("title", "", "project title")
	noBrowser := cli.Bool("no-browser", truth("T3CODE_NO_BROWSER"), "disable browser opening")
	bootstrap := cli.Bool("auto-bootstrap-project-from-cwd", truth("T3CODE_AUTO_BOOTSTRAP_PROJECT_FROM_CWD"), "add current project on startup")
	lan := cli.Bool("lan", truth("T3CODE_LAN"), "listen on the local network")
	showVersion := cli.BoolP("version", "v", false, "show version")
	help := cli.BoolP("help", "h", false, "show help")
	if e = cli.Parse(args); e != nil {
		return e
	}
	if *showVersion {
		fmt.Printf("t3go v%s\n", c.Version)
		return nil
	}
	cmd := cli.Args()
	if *help || len(cmd) > 0 && cmd[0] == "help" {
		fmt.Println("Usage: t3go [serve] [flags] [cwd]\n       t3go pair [--base-dir DIR]\n       t3go auth pairing create|list|revoke [flags]\n       t3go auth session issue|list|revoke [flags]\n       t3go auth connect-device list|approve|revoke [flags]\n       t3go project add DIR [--title TITLE]\n       t3go project rename PROJECT TITLE\n       t3go project remove PROJECT\n       t3go doctor [--base-dir DIR] [--fix] [--dry-run]\n       t3go policy settings [flags]\n       t3go theme show|set|clear [flags]\n       t3go workflow <subcommand> [flags]\n       t3go thread start PROJECT MESSAGE [--wait] [--json]\n       t3go thread send THREAD MESSAGE [--wait] [--json]\n       t3go thread list [--project PROJECT] [--json]\n       t3go thread show THREAD [--messages N] [--json]\n       t3go trace summary [--since WINDOW] [--limit N]")
		cli.PrintDefaults()
		return nil
	}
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
		return server.PairCLI(ctx, cwd, c.Base, append([]string{"--base-dir", c.Base}, cmd[1:]...))
	}
	if len(cmd) > 0 && cmd[0] == "project" {
		return server.ProjectCLI(c.Base, cmd[1:], *title)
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
