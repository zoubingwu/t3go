package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	qr "github.com/piglig/go-qr"
	"github.com/spf13/pflag"
)

type pairState struct {
	runtimeState
	Version, PID       int
	StartedAt, DevURL  string
	PrivateNetworkOnly bool
}
type pairDescriptor struct {
	EnvironmentID, Label, ServerVersion string
	Platform                            struct{ OS, Arch string }
	Capabilities                        map[string]json.RawMessage
	OrchestrationProtocolVersion        int
}
type pairTarget struct {
	state      pairState
	descriptor pairDescriptor
	dir        string
}

func probePairServer(ctx context.Context, origin string) (pairDescriptor, string) {
	var desc pairDescriptor
	raw, status := readEnvironmentDescriptor(ctx, origin, &http.Client{Timeout: 2500 * time.Millisecond})
	if status != "" {
		return desc, status
	}
	desc.OrchestrationProtocolVersion = 1
	if json.Unmarshal(raw, &desc) != nil ||
		strings.TrimSpace(desc.EnvironmentID) == "" || strings.TrimSpace(desc.Label) == "" || strings.TrimSpace(desc.ServerVersion) == "" ||
		!slices.Contains([]string{"darwin", "linux", "windows", "unknown"}, desc.Platform.OS) ||
		!slices.Contains([]string{"arm64", "x64", "other"}, desc.Platform.Arch) || desc.Capabilities == nil {
		return desc, "occupied"
	}
	return desc, "descriptor"
}

func readEnvironmentDescriptor(ctx context.Context, origin string, client *http.Client) (json.RawMessage, string) {
	u, err := url.Parse(origin)
	if err != nil || u.User != nil {
		return nil, "unreachable"
	}
	u.Path, u.RawPath, u.RawQuery, u.Fragment = "/.well-known/t3/environment", "", "", ""
	req, err := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
	if err != nil {
		return nil, "unreachable"
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, "unreachable"
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case 502, 503, 504:
		return nil, "unreachable"
	}
	var raw json.RawMessage
	if res.StatusCode/100 != 2 || json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&raw) != nil {
		return nil, "occupied"
	}
	return raw, ""
}

func worktreeHome(dir string) string {
	for {
		marker := filepath.Join(dir, ".git")
		if _, err := os.Stat(marker); err == nil {
			raw, err := os.ReadFile(marker)
			if err != nil {
				return ""
			}
			for line := range strings.SplitSeq(string(raw), "\n") {
				if gitdir, ok := strings.CutPrefix(strings.TrimSpace(line), "gitdir:"); ok {
					clean := filepath.ToSlash(filepath.Clean(strings.ReplaceAll(strings.TrimSpace(gitdir), "\\", "/")))
					parts := strings.FieldsFunc(clean, func(r rune) bool { return r == '/' })
					if len(parts) >= 3 && parts[len(parts)-2] == "worktrees" {
						return filepath.Join(dir, ".t3")
					}
					break
				}
			}
			return ""
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

func discoverPairTarget(ctx context.Context, base, cwd, explicit string) (pairTarget, error) {
	linked := false
	extra := ""
	if strings.TrimSpace(explicit) != "" {
		base = strings.TrimSpace(explicit)
		extra = " --base-dir " + shellWord(explicit)
	} else if local := worktreeHome(cwd); local != "" {
		base = local
		linked = true
	}
	if base == "~" || strings.HasPrefix(base, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return pairTarget{}, err
		}
		base = filepath.Join(home, strings.TrimPrefix(strings.TrimPrefix(base, "~"), "/"))
	}
	base, err := filepath.Abs(base)
	if err != nil {
		return pairTarget{}, err
	}
	var checked []string
	for _, variant := range []string{"userdata", "dev"} {
		dir := filepath.Join(base, variant)
		path := filepath.Join(dir, "server-runtime.json")
		checked = append(checked, "  checked "+path)
		raw, err := os.ReadFile(path)
		var state pairState
		if err != nil || json.Unmarshal(raw, &state) != nil || state.Version != 1 || state.Port < 1 || state.Port > 65535 || state.StartedAt == "" || !processAlive(state.PID) {
			continue
		}
		desc, result := probePairServer(ctx, state.Origin)
		if err := ctx.Err(); err != nil {
			return pairTarget{}, err
		}
		if result != "descriptor" {
			continue
		}
		if desc.OrchestrationProtocolVersion != 2 {
			return pairTarget{}, fmt.Errorf("The running T3 Code server (%s) speaks orchestration protocol %d, but this CLI speaks protocol 2.\nPair with the matching CLI instead: `npx t3@%s pair%s`.", desc.ServerVersion, desc.OrchestrationProtocolVersion, desc.ServerVersion, extra)
		}
		return pairTarget{state, desc, dir}, nil
	}
	if linked {
		checked = append(checked, "In a linked worktree, pass --base-dir to pair with a server outside it.")
	}
	return pairTarget{}, fmt.Errorf("No running T3 Code server found.\n%s\nStart one with `t3go serve%s`, or connect this machine with T3 Connect: `t3go connect%s`.", strings.Join(checked, "\n"), extra, extra)
}

var safeShellWord = regexp.MustCompile("^[a-zA-Z0-9_@%+=:,./-]+$")

func shellWord(s string) string {
	if runtime.GOOS == "windows" {
		escape := strings.NewReplacer("`", "``", "$", "`$", "\"", "\"\"", "“", "““", "”", "””", "„", "„„")
		return "\"" + escape.Replace(s) + "\""
	}
	if safeShellWord.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

var shortDuration = regexp.MustCompile("(?i)^([0-9]+)(ms|s|m|h|d|w)$")
var longDuration = regexp.MustCompile(`^(-?[0-9]+(?:\.[0-9]+)?)\s+(nanos?|micros?|millis?|seconds?|minutes?|hours?|days?|weeks?)$`)

// Pairing timestamps use epoch milliseconds. A valid release TTL can exceed
// the range of Go's nanosecond Duration while still fitting a JavaScript Date.
type pairingMillis float64

func pairTTL(input string) (pairingMillis, error) {
	input = strings.Trim(input, jsWhitespace)
	if input == "Infinity" {
		return pairingMillis(math.Inf(1)), nil
	}
	if input == "-Infinity" {
		return pairingMillis(math.Inf(-1)), nil
	}
	units := map[string]float64{"ms": 1, "s": 1000, "m": 60000, "h": 3600000, "d": 86400000, "w": 604800000, "nano": 1e-6, "micro": 1e-3, "milli": 1, "second": 1000, "minute": 60000, "hour": 3600000, "day": 86400000, "week": 604800000}
	match := shortDuration.FindStringSubmatch(input)
	short := match != nil
	if !short {
		match = longDuration.FindStringSubmatch(input)
		if match != nil {
			match[2] = strings.TrimSuffix(match[2], "s")
		}
	}
	if match == nil {
		return 0, fmt.Errorf("invalid token TTL %q", input)
	}
	n, err := strconv.ParseFloat(match[1], 64)
	if err != nil && (short || !errors.Is(err, strconv.ErrRange)) {
		return 0, fmt.Errorf("invalid token TTL %q", input)
	}
	v := n * units[strings.ToLower(match[2])]
	if math.Abs(v) < 1e6 {
		v = math.Round(v*1e6) / 1e6
	}
	return pairingMillis(v), nil
}

func renderPairQR(value string) (string, error) {
	code, err := qr.EncodeText(value, qr.Medium)
	if err != nil {
		return "", err
	}
	var rows []string
	for y := -2; y < code.Size()+2; y += 2 {
		var row strings.Builder
		for x := -2; x < code.Size()+2; x++ {
			a, b := code.Module(x, y), code.Module(x, y+1)
			switch {
			case a && b:
				row.WriteRune('█')
			case a:
				row.WriteRune('▀')
			case b:
				row.WriteRune('▄')
			default:
				row.WriteByte(' ')
			}
		}
		rows = append(rows, row.String())
	}
	return strings.Join(rows, "\n"), nil
}

func PairCLI(ctx context.Context, cwd, base string, args []string) error {
	flags := pflag.NewFlagSet("t3go pair", pflag.ContinueOnError)
	dir := flags.String("base-dir", "", "T3 Code data directory")
	scopes := flags.StringArray("scope", nil, "authorization scope to grant (repeatable)")
	ttlInput := flags.String("ttl", "5m", "token TTL, for example 5m, 1h, or 15 minutes")
	label := flags.String("label", "t3 pair", "label in the server's connections list")
	tail := flags.Bool("tailscale", false, "publish the server over Tailscale Serve HTTPS")
	port := flags.Int("tailscale-serve-port", 443, "Tailscale Serve HTTPS port")
	help := flags.BoolP("help", "h", false, "show help")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *help {
		fmt.Println("Usage: t3go pair [flags]\n\nMint a pairing token for a running T3 Code server and print it as a QR code.")
		flags.SetOutput(os.Stdout)
		flags.PrintDefaults()
		return nil
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected arguments to pair")
	}
	if *port < 1 || *port > 65535 {
		return errors.New("invalid Tailscale Serve port")
	}
	permissions := standard
	if len(*scopes) > 0 {
		permissions = nil
		for _, scope := range *scopes {
			if !slices.Contains(standard, scope) && scope != "relay:configure" {
				return fmt.Errorf("invalid authorization scope %q", scope)
			}
			if !slices.Contains(permissions, scope) {
				permissions = append(permissions, scope)
			}
		}
	}
	ttl, err := pairTTL(*ttlInput)
	if err != nil {
		return err
	}
	var config Config
	if err := config.LoadManagedPolicy(); err != nil {
		return err
	}
	target, err := discoverPairTarget(ctx, base, cwd, *dir)
	if err != nil {
		return err
	}
	var notes []string
	if !config.policy.allowsClient("remote") {
		detail := cannotPair
		if *tail {
			detail = cannotServeTail
		}
		return config.policy.refuse("remote clients", detail)
	}
	origin := target.state.DevURL
	if *tail {
		origin, notes, err = tailscalePair(ctx, target, *port)
		if err != nil {
			return err
		}
	} else {
		if origin == "" {
			origin = directPairOrigin(target.state)
		}
		u, err := url.Parse(origin)
		if err != nil {
			return err
		}
		if loopback(u.Hostname()) {
			notes = append(notes, "This URL is only reachable from this machine. To reach it from your other devices, run `t3go up`, or re-run with --tailscale.")
		} else if target.state.PrivateNetworkOnly {
			notes = append(notes, "This URL works only from this machine's local network. From elsewhere, re-run with --tailscale or use T3 Connect.")
		}
		if filepath.Base(target.dir) == "dev" && target.state.DevURL == "" {
			notes = append(notes, "This dev server did not record its web URL; restart it so pairing can go through the web origin.")
		}
	}
	return issuePair(target, origin, permissions, ttl, *label, notes)
}

// URLSearchParams uses the application/x-www-form-urlencoded percent-encode set.
func formEncode(value string) string {
	return strings.NewReplacer("~", "%7E", "%2A", "*").Replace(url.QueryEscape(value))
}

func issuePair(target pairTarget, origin string, scopes []string, ttl pairingMillis, label string, notes []string) error {
	u, err := url.ParseRequestURI(origin)
	if err != nil {
		return err
	}
	if u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return errors.New("invalid pairing origin")
	}
	u.Path, u.RawPath = "/pair", ""
	var query []string
	for part := range strings.SplitSeq(u.RawQuery, "&") {
		if part == "" {
			continue
		}
		key, value, _ := strings.Cut(part, "=")
		key, _ = url.QueryUnescape(key)
		value, _ = url.QueryUnescape(value)
		if key != "token" {
			query = append(query, formEncode(key)+"="+formEncode(value))
		}
	}
	u.RawQuery = strings.Join(query, "&")
	u.ForceQuery = false
	path := filepath.Join(target.dir, "statev2.sqlite")
	if _, err := os.Stat(path); err != nil {
		return err
	}
	db, err := openDB(path)
	if err != nil {
		return err
	}
	defer db.Close()
	s := Server{store: &store{db: db}}
	grant, err := s.pairing(scopes, "one-time-token", label, ttl)
	if err != nil {
		return err
	}
	token := grant["credential"].(string)
	u.Fragment = "token=" + token
	link := u.String()
	graphic, err := renderPairQR(link)
	if err != nil {
		return err
	}
	fmt.Printf("Pairing with %s (%s).\n\n%s\n\nPairing URL: %s\nApp link: t3code://pair?pairingUrl=%s\nToken: %s\nExpires: %s\n", target.descriptor.Label, target.state.Origin, graphic, link, formEncode(link), token, grant["expiresAt"])
	for _, note := range notes {
		fmt.Printf("\nNote: %s\n", note)
	}
	fmt.Println()
	return nil
}

func directPairOrigin(state pairState) string {
	host := strings.Trim(state.Host, "[]")
	if host == "" {
		host = "127.0.0.1"
	} else if net.ParseIP(host).IsUnspecified() {
		host = advertisedHost(host, state.PrivateNetworkOnly)
	}
	return "http://" + net.JoinHostPort(host, strconv.Itoa(state.Port))
}

func (s *Server) startupAccess(origin string, managed bool) (target, announcement string, err error) {
	if !s.Headless {
		if s.DevURL != "" {
			origin = s.DevURL
		}
		if s.Mode == "desktop" {
			return origin, "", nil
		}
	} else {
		origin = directPairOrigin(pairState{runtimeState: runtimeState{Host: s.Host, Port: s.Port}, PrivateNetworkOnly: s.PrivateNetworkOnly})
		if managed {
			return origin, "T3 Code server is ready.\nConnection string: " + origin + "\nRun `t3go pair` on this machine to connect a device.\n", nil
		}
	}
	grant, err := s.pairing(append(append([]string{}, standard...), "relay:configure"), "administrative-bootstrap", "", defaultPairTTL)
	if err != nil {
		return "", "", err
	}
	token := grant["credential"].(string)
	u, err := url.Parse(origin)
	if err != nil {
		return "", "", err
	}
	u.Path = "/pair"
	query := u.Query()
	query.Del("token")
	u.RawQuery = query.Encode()
	u.Fragment = "token=" + formEncode(token)
	link := u.String()
	if !s.Headless {
		return link, "Authentication required. Open T3 Code using the pairing URL.\n  pairingUrl: " + link, nil
	}
	graphic, err := renderPairQR(link)
	if err != nil {
		return "", "", err
	}
	lines := []string{"T3 Code server is ready.", "Connection string: " + origin, "Token: " + token, "Pairing URL: " + link, "App link: t3code://pair?pairingUrl=" + formEncode(link)}
	if !loopback(u.Hostname()) {
		lines = append(lines, "", "Warning: this address uses plain HTTP. Anyone on the same network can read the", "token and control this machine. Use it over a VPN or tailnet you trust.")
	}
	return link, strings.Join(append(lines, "", graphic, ""), "\n"), nil
}
