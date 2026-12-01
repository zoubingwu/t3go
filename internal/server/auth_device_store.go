package server

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf16"
)

type deviceRequest struct {
	Code   string     `json:"verificationCode"`
	Client *cliClient `json:"client,omitempty"`
}

type trustedDevice struct {
	Key string `json:"proofKeyThumbprint"`
	deviceRequest
	Approved string `json:"approvedAt"`
}

type storedPairing struct {
	pairingOutput
	subject       string
	key           *string
	request       *deviceRequest
	client        *cliClient
	approved      bool
	requires      int
	createdMillis int64
}

func deviceCode(key string) string {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	units := utf16.Encode([]rune(key))
	code := make([]byte, 0, 8)
	for _, ch := range utf16.Decode(units[:min(8, len(units))]) {
		i := max(0, strings.IndexRune(alphabet, ch))
		code = append(code, pairAlphabet[i%len(pairAlphabet)])
	}
	split := min(4, len(code))
	return string(code[:split]) + "-" + string(code[split:])
}

func metadata(raw *string) (*cliClient, error) {
	if raw == nil {
		return nil, nil
	}
	var fields object
	if err := json.Unmarshal([]byte(*raw), &fields); err != nil {
		return nil, err
	}
	c := cliClient{Device: rawString(fields, "deviceType")}
	if !validDevice(c.Device) {
		return nil, errors.New("invalid client device type")
	}
	for k, dest := range map[string]*string{"label": &c.Label, "ipAddress": &c.IP, "userAgent": &c.UserAgent, "os": &c.OS, "browser": &c.Browser} {
		if value, ok := fields[k]; ok {
			s, ok := value.(string)
			s = strings.Trim(s, jsWhitespace)
			if !ok || s == "" {
				return nil, errors.New("invalid client metadata")
			}
			*dest = s
		}
	}
	return &c, nil
}

func validDevice(device string) bool {
	return slices.Contains([]string{"desktop", "mobile", "tablet", "bot", "unknown"}, device)
}

func storedScopes(raw string) ([]string, error) {
	var scopes []string
	if err := json.Unmarshal([]byte(raw), &scopes); err != nil || scopes == nil {
		return nil, errors.New("invalid stored scopes")
	}
	for _, scope := range scopes {
		if scope != "review:write" && !slices.Contains(grantScopes, scope) {
			return nil, errors.New("invalid stored scope")
		}
	}
	return scopes, nil
}

const activePairingsSQL = `SELECT id, COALESCE(label,''), scopes, created_at, expires_at, subject, method, requires_connect_approval,
 EXISTS(SELECT 1 FROM auth_connect_devices d WHERE d.proof_key_thumbprint=l.proof_key_thumbprint),
 requested_client_json,proof_key_thumbprint FROM auth_pairing_links l
 WHERE revoked_at IS NULL AND consumed_at IS NULL AND expires_at>?`

func readPairing(row interface{ Scan(...any) error }) (p storedPairing, err error) {
	var scopes, method string
	var rawClient *string
	err = row.Scan(&p.ID, &p.Label, &scopes, &p.Created, &p.Expires, &p.subject, &method, &p.requires, &p.approved, &rawClient, &p.key)
	if err != nil {
		return p, err
	}
	if method != "one-time-token" && method != "desktop-bootstrap" || p.requires != 0 && p.requires != 1 {
		return p, errors.New("invalid stored pairing")
	}
	p.Scopes, err = storedScopes(scopes)
	if err != nil {
		return p, err
	}
	p.client, err = metadata(rawClient)
	if err != nil {
		return p, err
	}
	created, ok := legacyTime(p.Created)
	if !ok {
		return p, errors.New("invalid pairing creation time")
	}
	expires, ok := legacyTime(p.Expires)
	if !ok {
		return p, errors.New("invalid pairing expiry")
	}
	p.createdMillis = created
	p.Created, p.Expires = iso(time.UnixMilli(created)), iso(time.UnixMilli(expires))
	if p.requires == 1 && p.key != nil && *p.key != "" {
		p.request = &deviceRequest{deviceCode(*p.key), p.client}
	}
	return p, nil
}

func (s *Server) activePairings(ctx context.Context, includeInternal bool) ([]storedPairing, error) {
	rows, err := s.db.QueryContext(ctx, activePairingsSQL+" ORDER BY created_at DESC,id DESC", now())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all := []storedPairing{}
	for rows.Next() {
		p, err := readPairing(rows)
		if err != nil {
			return nil, err
		}
		if p.requires == 1 && p.approved || !includeInternal && (p.subject == "administrative-bootstrap" || strings.HasPrefix(p.subject, "mcp-approval:")) {
			continue
		}
		all = append(all, p)
	}
	slices.SortStableFunc(all, func(a, b storedPairing) int { return cmp.Compare(b.createdMillis, a.createdMillis) })
	return all, rows.Err()
}

func (s *Server) trustedDevices(ctx context.Context) ([]trustedDevice, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT proof_key_thumbprint,client_json,approved_at FROM auth_connect_devices ORDER BY approved_at DESC,proof_key_thumbprint")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all := []trustedDevice{}
	for rows.Next() {
		var d trustedDevice
		var raw *string
		if err := rows.Scan(&d.Key, &raw, &d.Approved); err != nil {
			return nil, err
		}
		if d.Client, err = metadata(raw); err != nil {
			return nil, err
		}
		stamp, ok := legacyTime(d.Approved)
		if !ok {
			return nil, errors.New("invalid approval timestamp")
		}
		d.Code, d.Approved = deviceCode(d.Key), iso(time.UnixMilli(stamp))
		all = append(all, d)
	}
	return all, rows.Err()
}

func (s *Server) approveDevice(ctx context.Context, id string) (bool, error) {
	s.accessWrites.Lock()
	defer s.accessWrites.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	stamp := now()
	p, err := readPairing(tx.QueryRowContext(ctx, activePairingsSQL+" AND l.id=?", stamp, id))
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if p.requires != 1 || p.key == nil {
		return false, nil
	}
	var metadataJSON any
	if p.client != nil {
		metadataJSON = jsJSON(p.client)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO auth_connect_devices(proof_key_thumbprint,client_json,approved_at) VALUES (?,?,?)
 ON CONFLICT(proof_key_thumbprint) DO UPDATE SET client_json=COALESCE(excluded.client_json,auth_connect_devices.client_json)`, *p.key, metadataJSON, stamp)
	if err != nil {
		return false, err
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	s.publishAccess(pairingRemoved(id), accessChange{kind: "snapshot"})
	return true, nil
}
