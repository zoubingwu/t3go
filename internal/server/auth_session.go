package server

import (
	"cmp"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

//go:embed auth_session_help.json
var sessionHelpJSON []byte
var sessionHelp = cliHelpText(sessionHelpJSON)

type cliClient struct {
	Label     string `json:"label,omitempty"`
	IP        string `json:"ipAddress,omitempty"`
	UserAgent string `json:"userAgent,omitempty"`
	Device    string `json:"deviceType"`
	OS        string `json:"os,omitempty"`
	Browser   string `json:"browser,omitempty"`
}

func (c cliClient) description() string {
	parts := []string{c.Label}
	if c.Device != "unknown" {
		parts = append(parts, c.Device)
	}
	parts = append(parts, c.OS, c.Browser, c.IP)
	parts = slices.DeleteFunc(parts, func(s string) bool { return s == "" })
	if len(parts) == 0 {
		return "unlabeled client"
	}
	return strings.Join(parts, " | ")
}

type cliSession struct {
	ID      string    `json:"sessionId"`
	Token   string    `json:"token,omitempty"`
	Method  string    `json:"method"`
	Scopes  []string  `json:"scopes"`
	Subject string    `json:"subject"`
	Client  cliClient `json:"client"`
}
type listedSession struct {
	cliSession
	Connected bool    `json:"connected"`
	Issued    string  `json:"issuedAt"`
	Expires   string  `json:"expiresAt"`
	Last      *string `json:"lastConnectedAt"`
}

func (s *Server) issueBearer(subject, label string, scopes []string, ttl pairingMillis) (claims, error) {
	issued := time.Now().UnixMilli()
	expires := float64(issued) + float64(ttl)
	if math.Abs(expires) > 8.64e15 || math.IsNaN(expires) {
		return claims{}, invalidPairDate
	}
	c := claims{Version: 1, Kind: "session", ID: uuid.NewString(), Subject: subject, Scopes: scopes, Method: "bearer-access-token", Issued: issued, Expires: int64(expires)}
	_, err := s.db.Exec(`INSERT INTO auth_sessions(session_id,subject,scopes,method,client_label,client_device_type,issued_at,expires_at) VALUES (?,?,?,?,NULLIF(?,''),'bot',?,?)`, c.ID, subject, jsonValue(scopes), c.Method, label, iso(time.UnixMilli(issued)), iso(time.UnixMilli(c.Expires)))
	return c, err
}

func (s *Server) sessionCLI(ctx context.Context, c *cliArgs, o cliAuthOptions) error {
	switch c.sub {
	case "issue":
		token, err := s.issueBearer(o.subject, o.label, o.scopes, o.ttl)
		if errors.Is(err, invalidPairDate) {
			return authCLIError("RangeError", err.Error())
		}
		if err != nil {
			return authCLIError("ServerAuthSessionTokenIssueError", "Failed to issue session token.")
		}
		session := cliSession{ID: token.ID, Token: signed(s.key, token), Method: token.Method, Scopes: token.Scopes, Subject: token.Subject, Client: cliClient{Label: o.label, Device: "bot"}}
		expires := iso(time.UnixMilli(token.Expires))
		switch {
		case o.tokenOnly:
			fmt.Printf("%s\n\n", session.Token)
		case o.json:
			return printAuthJSON(struct {
				cliSession
				Expires string `json:"expiresAt"`
			}{session, expires})
		default:
			fmt.Printf("Issued bearer access token %s.\nScopes: %s\nToken: %s\nSubject: %s\nClient: %s\nExpires at: %s\n\n", session.ID, strings.Join(session.Scopes, " "), session.Token, session.Subject, session.Client.description(), expires)
		}
	case "list":
		all, err := s.listSessions(ctx)
		if err != nil {
			return authCLIError("ServerAuthSessionsListError", "Failed to list sessions.")
		}
		if o.json {
			return printAuthJSON(all)
		}
		if len(all) == 0 {
			fmt.Println("No active sessions.")
		}
		for i, v := range all {
			if i > 0 {
				fmt.Println()
			}
			last := "never"
			if v.Last != nil {
				last = *v.Last
			}
			id := v.ID
			if v.Connected {
				id += " connected"
			}
			fmt.Printf("%s\n  scopes: %s\n  method: %s\n  subject: %s\n  client: %s\n  issued: %s\n  last connected: %s\n  expires: %s\n", id, strings.Join(v.Scopes, " "), v.Method, v.Subject, v.Client.description(), v.Issued, last, v.Expires)
		}
		fmt.Println()
	case "revoke":
		ok, err := s.changeCLIAccess(ctx, "/api/auth/clients/revoke", "revoked", object{"sessionId": c.target}, func() (bool, error) { return s.revokeClientSession(ctx, "", c.target) })
		if err != nil {
			return err
		}
		if ok {
			fmt.Printf("Revoked session %s.\n\n", c.target)
		} else {
			fmt.Printf("No active session found for %s.\n\n", c.target)
		}
	}
	return nil
}

func (s *Server) listSessions(ctx context.Context) ([]listedSession, error) {
	s.mu.Lock()
	connected := map[string]bool{}
	for id := range s.connections {
		connected[id] = true
	}
	s.mu.Unlock()
	rows, err := s.db.QueryContext(ctx, sessionColumns+` FROM auth_sessions WHERE revoked_at IS NULL AND (expires_at>? OR session_id IN (SELECT key FROM json_each(?))) ORDER BY issued_at DESC,session_id DESC`, now(), jsonValue(connected))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all := []listedSession{}
	for rows.Next() {
		v, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		v.Connected = connected[v.ID]
		all = append(all, v)
	}
	slices.SortStableFunc(all, func(a, b listedSession) int {
		am, bm := slices.Contains(a.Scopes, "access:write"), slices.Contains(b.Scopes, "access:write")
		if am != bm {
			if am {
				return -1
			}
			return 1
		}
		if a.Connected != b.Connected {
			if a.Connected {
				return -1
			}
			return 1
		}
		at, _ := legacyTime(a.Issued)
		bt, _ := legacyTime(b.Issued)
		return cmp.Compare(bt, at)
	})
	return all, rows.Err()
}

const sessionColumns = `SELECT session_id,method,scopes,subject,COALESCE(client_label,''),COALESCE(client_ip_address,''),COALESCE(client_user_agent,''),client_device_type,COALESCE(client_os,''),COALESCE(client_browser,''),issued_at,expires_at,last_connected_at`

func scanSession(row interface{ Scan(...any) error }) (listedSession, error) {
	var v listedSession
	var scopes string
	c := &v.Client
	if err := row.Scan(&v.ID, &v.Method, &scopes, &v.Subject, &c.Label, &c.IP, &c.UserAgent, &c.Device, &c.OS, &c.Browser, &v.Issued, &v.Expires, &v.Last); err != nil {
		return v, err
	}
	v.ID = strings.Trim(v.ID, jsWhitespace)
	if v.ID == "" || !slices.Contains([]string{"browser-session-cookie", "bearer-access-token", "dpop-access-token"}, v.Method) || !validDevice(c.Device) {
		return v, errors.New("invalid stored session")
	}
	var err error
	v.Scopes, err = storedScopes(scopes)
	if err != nil {
		return v, err
	}
	for _, p := range []*string{&v.Issued, &v.Expires, v.Last} {
		if p == nil {
			continue
		}
		ms, ok := legacyTime(*p)
		if !ok {
			return v, errors.New("invalid session timestamp")
		}
		*p = iso(time.UnixMilli(ms))
	}
	return v, nil
}
