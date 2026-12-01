package server

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"

	"net/netip"
	"slices"
	"strconv"
	"strings"
)

func normalizedHost(h string) string {
	h = strings.TrimPrefix(strings.ToLower(h), "[")
	return strings.TrimRight(strings.TrimSuffix(h, "]"), ".")
}

func localBindHost(host string) string {
	host = normalizedHost(host)
	if host == "localhost" {
		return "127.0.0.1"
	}
	ip, err := netip.ParseAddr(host)
	if host == "::1" || err == nil && ip.Is4() && ip.IsLoopback() {
		return host
	}
	return ""
}

func (p *policyDocument) allowsClient(kind string) bool {
	if p == nil {
		return true
	}
	limits, _ := p.data["limits"].(object)
	clients, specified := limits["clients"].([]any)
	return !specified || slices.Contains(clients, any(kind))
}

func (p *policyDocument) allowsConnect() bool {
	if p == nil {
		return true
	}
	limits, _ := p.data["limits"].(object)
	return limits["connect"] != false && p.allowsClient("remote")
}

type clientPolicyError struct{ message string }

func (e *clientPolicyError) Error() string { return e.message }

func (p *policyDocument) refuse(action, detail string) error {
	org, _ := p.data["organization"].(string)
	if org == "" {
		org = "Your organization"
	}
	if detail != "" {
		detail = ", " + detail
	}
	return &clientPolicyError{org + "'s policy does not allow " + action + detail + "."}
}

const cannotPair = "so this server cannot create pairing links"
const cannotServeTail = "so Tailscale Serve cannot be turned on"

func (c *Config) checkClientPolicy() error {
	p := c.policy
	local := localBindHost(c.Host)
	if local == "" {
		if p.allowsClient("remote") {
			return nil
		}
		host := c.Host
		if host == "" {
			host = "every interface"
		}
		detail := "so the server cannot listen on " + host
		if c.PrivateNetworkOnly {
			detail = "so the background service cannot listen on private networks; set T3CODE_HOST=127.0.0.1 in its service.env"
		}
		return p.refuse("remote clients", detail)
	}
	client, action := "local-browser", "browsers on this machine"
	if c.Mode == "desktop" {
		client, action = "desktop", "the desktop app"
	}
	if !p.allowsClient(client) {
		return p.refuse(action, "")
	}
	if !p.allowsClient("remote") {
		if c.TailscaleServe {
			return p.refuse("remote clients", cannotServeTail)
		}
		c.Host = local
	}
	return nil
}

// Session addresses use the upstream host classifier, which also recognizes legacy
// dotted IPv4 strings with leading zeroes. Bind addresses use strict IP literals.
func localSessionHost(raw string) bool {
	host := normalizedHost(raw)
	if host == "localhost" || host == "::1" {
		return true
	}
	parts := strings.Split(host, ".")
	if len(parts) != 4 {
		return false
	}
	for i, part := range parts {
		value, ok := jsNumber(part)
		if !ok || value < 0 || value > 255 || value != float64(int(value)) || i == 0 && value != 127 {
			return false
		}
	}
	return true
}

func (s *Server) revokePolicyClients(ctx context.Context) error {
	if s.policy.allowsConnect() {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stamp := now()
	localOnly := !s.policy.allowsClient("remote")
	if localOnly {
		rows, err := tx.QueryContext(ctx, "SELECT session_id,client_ip_address FROM auth_sessions WHERE subject='administrative-bootstrap' AND client_ip_address IS NOT NULL AND revoked_at IS NULL AND expires_at>?", stamp)
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var id, addr string
			if err := rows.Scan(&id, &addr); err != nil {
				rows.Close()
				return err
			}
			if !localSessionHost(addr) {
				ids = append(ids, id)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for _, id := range ids {
			if _, err = tx.ExecContext(ctx, "UPDATE auth_sessions SET revoked_at=? WHERE session_id=?", stamp, id); err != nil {
				return err
			}
		}
	}
	if _, err = tx.ExecContext(ctx, "UPDATE auth_sessions SET revoked_at=? WHERE revoked_at IS NULL AND expires_at>? AND (subject='cloud-connect' OR (? AND subject='one-time-token'))", stamp, stamp, localOnly); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE auth_pairing_links
		SET revoked_at=?, connect_denied=requires_connect_approval
		WHERE consumed_at IS NULL AND revoked_at IS NULL AND expires_at>?
		AND NOT (requires_connect_approval=1 AND proof_key_thumbprint IN
			(SELECT proof_key_thumbprint FROM auth_connect_devices))
		AND (subject='cloud-connect' OR (? AND (subject='one-time-token' OR subject GLOB 'mcp-approval:*')))`, stamp, stamp, localOnly); err != nil {
		return err
	}
	return tx.Commit()
}

func (c *Config) checkPolicyPort(ctx context.Context) error {
	if c.policy.allowsClient("remote") {
		return nil
	}
	probe, err := c.listen()
	if err != nil {
		return c.policy.refuse("remote clients", fmt.Sprintf("so the server does not start while it cannot bind %s:%d; if another app holds that port, the server would take over its Tailscale Serve routes", c.Host, c.Port))
	}
	c.Port = probe.Addr().(*net.TCPAddr).Port
	c.AutoPort = false
	probe.Close()
	return c.closePolicyRoutes(ctx)
}

func jsNumber(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, true
	}
	if strings.Contains(s, "_") {
		return 0, false
	}
	if len(s) > 2 && s[0] == '0' && strings.ContainsRune("xXoObB", rune(s[1])) {
		n, err := strconv.ParseUint(s, 0, 64)
		return float64(n), err == nil
	}
	if strings.ContainsAny(s, "xXpP") {
		return 0, false
	}
	n, err := strconv.ParseFloat(s, 64)
	return n, err == nil && !math.IsNaN(n) && !math.IsInf(n, 0)
}

func (s *Server) clearDisabledCloudLink() {
	if s.policy.allowsConnect() {
		return
	}
	for _, name := range []string{
		"cloud-linked-user-id", "cloud-relay-url", "cloud-relay-issuer",
		"cloud-relay-environment-credential", "cloud-mint-ed25519-public-key",
		"cloud-endpoint-runtime-config", "cloud-endpoint-confirmed-origin",
		"cloud-publish-agent-activity", "cloud-hold-webhooks-while-offline",
		"cloud-link-revoked", "cloud-cli-desired-link",
	} {
		err := os.Remove(filepath.Join(s.dir, "secrets", name+".bin"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			fmt.Fprintln(os.Stderr, "Failed to clear disabled T3 Connect configuration:", err)
			return
		}
	}
}
