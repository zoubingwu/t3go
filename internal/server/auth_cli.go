package server

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	weburl "github.com/nationallibraryofnorway/whatwg-url/url"
)

//go:embed auth_pairing_help.json
var pairingHelpJSON []byte
var pairingHelp = cliHelpText(pairingHelpJSON)
var authGroupHelp = map[string]map[string]string{
	"pairing": pairingHelp, "session": sessionHelp, "connect-device": deviceHelp,
}
var authHelp = func() map[string]string {
	help := map[string]string{"": pairingHelp["auth"]}
	for group, entries := range authGroupHelp {
		for action, text := range entries {
			if action != "auth" {
				help[strings.TrimSpace(group+" "+action)] = text
			}
		}
	}
	return help
}()
var grantScopes = strings.Fields("orchestration:read orchestration:operate settings:write providers:manage environment:maintain preview:operate diagnostics:read terminal:read terminal:operate filesystem:read filesystem:write source-control:write access:read access:write relay:read relay:write relay:configure")

type cliAuthOptions struct {
	dir, label, baseURL string
	scopes              []string
	ttl                 pairingMillis
	json, tokenOnly     bool
	subject             string
}

func (c *cliArgs) first(name string) string {
	if v := c.values[name]; len(v) > 0 {
		return v[0]
	}
	return ""
}

func authOptions(c *cliArgs, help map[string]string, argument string) (cliAuthOptions, error) {
	o := cliAuthOptions{ttl: defaultPairTTL, label: c.first("--label"), baseURL: c.first("--base-url")}
	invalid := func(name, value, expected string) error {
		fmt.Print(help[c.sub])
		return policyUserError(fmt.Sprintf("Invalid value for flag %s: %s. Expected: %s", name, jsJSON(value), expected))
	}
	for _, flag := range []string{"--json", "--token-only"} {
		v := c.values[flag]
		if len(v) == 0 {
			continue
		}
		idx := slices.Index(cliBooleans, v[0])
		if idx < 0 {
			fmt.Print(help[c.sub])
			return o, policyUserError("Invalid value for flag " + flag + ": " + jsJSON(v[0]) + ". Expected \"" + strings.Join(cliBooleans, "\" | \"") + "\"")
		}
		if flag == "--json" {
			o.json = idx < 5
		} else {
			o.tokenOnly = idx < 5
		}
	}
	for _, name := range []string{"--dev-url", "--base-url"} {
		if v := c.values[name]; len(v) > 0 {
			u, err := weburl.Parse(v[0])
			if err != nil {
				return o, invalid(name, v[0], "Schema validation failed: Expected a valid URL string")
			}
			if name == "--base-url" && u.Scheme() != "http" && u.Scheme() != "https" {
				return o, invalid(name, v[0], "Schema validation failed: Expected an http:// or https:// URL")
			}
		}
	}
	for _, v := range c.values["--scope"] {
		if !slices.Contains(grantScopes, v) {
			return o, invalid("--scope", v, "\""+strings.Join(grantScopes, "\" | \"")+"\"")
		}
		if !slices.Contains(o.scopes, v) {
			o.scopes = append(o.scopes, v)
		}
	}
	if len(o.scopes) == 0 {
		o.scopes = standard
	}
	if c.sub == "issue" {
		o.ttl = 30 * 24 * 60 * 60 * 1000
		o.subject = "cli-issued-session"
		if v := c.values["--subject"]; len(v) > 0 {
			o.subject = v[0]
		}
	}
	if v := c.values["--ttl"]; len(v) > 0 {
		ttl, err := pairTTL(v[0])
		if err != nil {
			return o, invalid("--ttl", v[0], "Schema validation failed: Invalid duration. Use values like 5m, 1h, 30d, or 15 minutes.")
		}
		o.ttl = ttl
	}
	if c.sub == "revoke" && argument != "code" {
		id := strings.Trim(c.target, jsWhitespace)
		if id == "" {
			fmt.Print(help[c.sub])
			return o, policyUserError("Invalid value for argument <" + argument + ">: " + jsJSON(c.target) + ". Expected: Schema validation failed: Expected a non-blank string")
		}
		c.target = id
	}
	base := c.first("--base-dir")
	if len(c.values["--base-dir"]) == 0 {
		base = os.Getenv("T3CODE_HOME")
	}
	sub := "userdata"
	if base == "" {
		base = "~/.t3"
		if c.first("--dev-url") != "" || os.Getenv("VITE_DEV_SERVER_URL") != "" {
			sub = "dev"
		}
	}
	o.dir = filepath.Join(absDir(expandHome(strings.Trim(base, jsWhitespace))), sub)
	return o, nil
}

type pairingOutput struct {
	ID         string   `json:"id"`
	Credential string   `json:"credential,omitempty"`
	Label      string   `json:"label,omitempty"`
	Scopes     []string `json:"scopes"`
	Created    string   `json:"createdAt,omitempty"`
	Expires    string   `json:"expiresAt"`
	URL        string   `json:"pairUrl,omitempty"`
}

func printAuthJSON(v any) error {
	var out bytes.Buffer
	if err := json.Indent(&out, []byte(jsJSON(v)), "", "  "); err != nil {
		return err
	}
	_, err := fmt.Fprintf(os.Stdout, "%s\n\n", out.Bytes())
	return err
}

func authCLIError(tag, msg string) error {
	fmt.Printf("[%s] ERROR (#2): %s: %s\n", time.Now().Format("15:04:05.000"), tag, msg)
	return ErrCLIReported
}

func (s *Server) createCLIPairing(o cliAuthOptions) error {
	if !s.policy.allowsClient("remote") {
		return s.policy.refuse("remote clients", cannotPair)
	}
	v, err := s.pairing(o.scopes, "one-time-token", o.label, o.ttl)
	if err != nil {
		if errors.Is(err, invalidPairDate) {
			return authCLIError("RangeError", err.Error())
		}
		return authCLIError("ServerAuthPairingLinkCreationError", "Failed to create pairing link.")
	}
	out := pairingOutput{ID: str(v, "id"), Credential: str(v, "credential"), Label: o.label, Scopes: o.scopes, Expires: str(v, "expiresAt")}
	if o.baseURL != "" {
		u, err := weburl.ParseRef(o.baseURL, "/pair")
		if err != nil {
			return err
		}
		u.SetHash("token=" + formEncode(out.Credential))
		out.URL = u.Href(false)
	}
	if o.json {
		return printAuthJSON(out)
	}
	fmt.Printf("Issued client pairing token %s.\nToken: %s\n", out.ID, out.Credential)
	if out.URL != "" {
		fmt.Printf("Pair URL: %s\n", out.URL)
	}
	fmt.Printf("Expires at: %s\n\n", out.Expires)
	return nil
}

func (s *Server) listCLIPairing(asJSON bool) error {
	links, err := s.activePairings(s.ctx, false)
	if err != nil {
		return authCLIError("ServerAuthPairingLinksListError", "Failed to list pairing links.")
	}
	all := make([]pairingOutput, 0, len(links))
	for _, link := range links {
		all = append(all, link.pairingOutput)
	}
	if asJSON {
		return printAuthJSON(all)
	}
	if len(all) == 0 {
		fmt.Println("No active pairing credentials.")
		fmt.Println()
		return nil
	}
	for i, p := range all {
		if i > 0 {
			fmt.Println()
		}
		title := p.ID
		if p.Label != "" {
			title += " (" + p.Label + ")"
		}
		fmt.Printf("%s\n  scopes: %s\n  created: %s\n  expires: %s\n", title, strings.Join(p.Scopes, " "), p.Created, p.Expires)
	}
	fmt.Println()
	return nil
}

func AuthCLI(ctx context.Context, args []string, version string) error {
	location := []string{"--base-dir", "--dev-url"}
	list := cliSubcommand{flags: append(slices.Clone(location), "--json"), boolean: []string{"--json"}}
	create := func(flags, booleans string) cliSubcommand {
		return cliSubcommand{
			flags: append(slices.Clone(location), strings.Fields(flags)...), boolean: strings.Fields(booleans),
			repeated: []string{"--scope"}, expected: map[string]string{"--scope": strings.Join(grantScopes, " | ")},
		}
	}
	device := cliSubcommand{argument: "code", flags: location}
	c, err := parseCLIGroup(args, version, "t3go auth", authHelp, map[string]cliSubcommand{
		"pairing create": create("--scope --ttl --label --base-url --json", "--json"),
		"session issue":  create("--scope --ttl --label --subject --token-only --json", "--json --token-only"),
		"pairing list":   list, "session list": list, "connect-device list": list,
		"pairing revoke": {argument: "id", flags: location}, "session revoke": {argument: "session-id", flags: location},
		"connect-device approve": device, "connect-device revoke": device,
	})
	if err != nil || c == nil {
		return err
	}
	group, action, leaf := strings.Cut(c.sub, " ")
	if !leaf {
		fmt.Print(authHelp[group])
		return nil
	}
	c.sub = action
	argument := map[string]string{"pairing": "id", "session": "session-id", "connect-device": "code"}[group]
	o, err := authOptions(c, authGroupHelp[group], argument)
	if err != nil {
		return err
	}
	var config Config
	if err = config.LoadManagedPolicy(); err != nil {
		return err
	}
	s, err := openCLIAuth(ctx, o.dir, config, o.json || o.tokenOnly || slices.Contains([]string{"warn", "warning", "error", "fatal", "none"}, c.level))
	if err != nil {
		return err
	}
	defer s.store.close()
	if group == "connect-device" {
		return s.deviceCLI(ctx, c, o.json)
	}
	if group == "session" {
		return s.sessionCLI(ctx, c, o)
	}
	switch c.sub {
	case "create":
		return s.createCLIPairing(o)
	case "list":
		return s.listCLIPairing(o.json)
	case "revoke":
		revoked, err := s.changeCLIAccess(ctx, "/api/auth/pairing-links/revoke", "revoked", object{"id": c.target}, func() (bool, error) {
			res, err := s.revokePairing(c.target)
			if err != nil {
				return false, err
			}
			n, err := res.RowsAffected()
			return n != 0, err
		})
		if err != nil {
			return err
		}
		if revoked {
			fmt.Printf("Revoked pairing credential %s.\n\n", c.target)
		} else {
			fmt.Printf("No active pairing credential found for %s.\n\n", c.target)
		}
		return nil
	}
	return errors.New("expected an auth command")
}
