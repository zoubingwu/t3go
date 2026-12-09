package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	weburl "github.com/nationallibraryofnorway/whatwg-url/url"
)

const peerRedirectURI = "http://127.0.0.1/t3code-peer-link"

func peerRandom(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)
	return b
}

func peerRefusal(stage string, v object) *rpcFailure {
	message, ok := v["error_description"].(string)
	code := rawString(v, "error")
	switch stage {
	case "register":
		if ok && (code == "invalid_client_metadata" || code == "invalid_redirect_uri") {
			return peerFailure("pairing_rejected", "The peer refused to register this environment: "+message)
		}
	case "decision":
		if m, ok := v["message"].(string); ok && v["_tag"] == "AuthMcpApprovalError" {
			return peerFailure("pairing_rejected", m)
		}
	case "token":
		if ok && slices.Contains([]string{"invalid_request", "invalid_client", "invalid_grant", "unsupported_grant_type"}, code) {
			return peerFailure("pairing_rejected", "The peer refused the sign-in: "+message)
		}
	}
	return nil
}

func peerOAuth(ctx context.Context, origin, stage, shape string, payload any) (object, error) {
	contentType := "application/json"
	var body string
	if form, ok := payload.(url.Values); ok {
		contentType = "application/x-www-form-urlencoded"
		body = form.Encode()
	} else {
		body = jsJSON(payload)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+"/oauth/mcp/"+stage, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/json")
	fail := func(reason, message, detail string) *rpcFailure {
		e := peerFailure(reason, origin+message)
		name := "HttpClientError"
		if reason == "incompatible" {
			name = "SchemaError"
		}
		e.value["cause"] = namedCause(name, detail, nil)
		return e
	}
	resp, err := peerHTTP.Do(req)
	if err != nil {
		failure := fail("unreachable", " stopped answering while linking.", "Transport error (POST "+req.URL.String()+")")
		var detail object
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			detail = namedCause("SocketError", "other side closed", nil)
		}
		asObject(failure.value["cause"])["cause"] = namedCause("TypeError", "fetch failed", detail)
		return nil, failure
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
	var v any
	jsonOK := err == nil && len(data) <= 1<<20 && json.Unmarshal(data, &v) == nil
	if resp.StatusCode == 400 && jsonOK {
		if refusal := peerRefusal(stage, asObject(v)); refusal != nil {
			return nil, refusal
		}
	}
	want := http.StatusOK
	if stage == "register" {
		want = http.StatusCreated
	}
	target := fmt.Sprintf("(%d POST %s)", resp.StatusCode, req.URL)
	if resp.StatusCode == 400 {
		return nil, fail("unreachable", " stopped answering while linking.", "StatusCode error "+target)
	}
	if resp.StatusCode != want {
		return nil, fail("unreachable", " stopped answering while linking.", "Decode: undeclared status code "+target)
	}
	if !jsonOK {
		return nil, fail("incompatible", " answered in a shape this version does not understand. Update both environments.", "Expected a valid JSON string")
	}
	id := storageContracts.Roots[shape]
	if decoded, ok := decodeStoredShape(id, v, ""); ok {
		return asObject(decoded), nil
	}
	return nil, fail("incompatible", " answered in a shape this version does not understand. Update both environments.", settingShapeError(id, v, "").Error())
}

func (s *Server) signInPeer(ctx context.Context, origin string, input object) (object, error) {
	reg, err := peerOAuth(ctx, origin, "register", "AuthMcpRegisteredClient", object{"client_name": "T3 Code · " + s.environmentLabel(), "redirect_uris": []string{peerRedirectURI}, "software_id": "t3code-peer-link"})
	if err != nil {
		return nil, err
	}
	verifier := base64.RawURLEncoding.EncodeToString(peerRandom(32))
	challenge := sha256.Sum256([]byte(verifier))
	state := base64.RawURLEncoding.EncodeToString(peerRandom(16))
	resource := origin + "/mcp"
	clientID := rawString(reg, "client_id")
	approval, err := peerOAuth(ctx, origin, "decision", "AuthMcpApprovalRedirect", object{"authorization": object{"response_type": "code", "client_id": clientID, "redirect_uri": peerRedirectURI, "code_challenge": base64.RawURLEncoding.EncodeToString(challenge[:]), "code_challenge_method": "S256", "state": state, "resource": resource}, "decision": object{"_tag": "pairing-code", "access": input["access"], "code": input["pairingCode"]}})
	if err != nil {
		return nil, err
	}
	u, err := weburl.Parse(rawString(approval, "redirectTo"))
	if err != nil {
		return nil, peerFailure("incompatible", origin+" answered the sign-in with an address this version cannot read. Update both environments.")
	}
	query := u.SearchParams()
	if !query.Has("code") || query.Get("state") != state {
		msg := "The peer did not approve the link. Check the pairing code and try again."
		if query.Has("error_description") {
			msg = query.Get("error_description")
		}
		return nil, peerFailure("pairing_rejected", msg)
	}
	return peerOAuth(ctx, origin, "token", "AuthMcpTokenResult", url.Values{"grant_type": {"authorization_code"}, "code": {query.Get("code")}, "redirect_uri": {peerRedirectURI}, "client_id": {clientID}, "code_verifier": {verifier}, "resource": {resource}})
}

func (s *Server) linkPeer(ctx context.Context, input object) (*peerLink, error) {
	link, _, err := s.pairPeer(ctx, input, false)
	return link, err
}

func (s *Server) pairPeer(ctx context.Context, input object, keepCurrent bool) (*peerLink, bool, error) {
	if !s.linksEnabled() {
		return nil, false, peerFailure("disabled", linkedEnvironmentsOff)
	}
	addresses, err := selectPeerAddresses(ctx, input)
	if err != nil {
		return nil, false, err
	}
	id := rawString(addresses.descriptor, "environmentId")
	label := rawString(addresses.descriptor, "label")
	primary := addresses.origins[0]
	existing, err := s.readPeerLinks(ctx, id)
	if err != nil {
		return nil, false, err
	}
	if len(existing) > 0 {
		link := existing[0]
		if expires, _ := legacyTime(link.ExpiresAt); expires > time.Now().UnixMilli() {
			if keepCurrent {
				return &link, true, nil
			}
			if input["expectedEnvironmentId"] == nil && !slices.Contains(link.URLs, primary) {
				return nil, false, peerFailure("pairing_rejected", primary+" answers as "+link.Label+", which is already linked at another address. If "+link.Label+" moved, forget that link first.")
			}
		}
	}
	if id == s.id {
		return nil, false, peerFailure("self", "That address is this environment.")
	}
	caps := asObject(addresses.descriptor["capabilities"])
	if caps["mcpModeLimitHeader"] != true || caps["linkFence"] != true {
		return nil, false, peerFailure("incompatible", label+" runs a T3 Code version that cannot keep a linked agent's limits. Update it, then link again.")
	}
	issued, err := s.signInPeer(ctx, primary, input)
	if err != nil {
		return nil, false, err
	}
	now := time.Now().UnixMilli()
	stamp := iso(time.UnixMilli(now))
	link := &peerLink{EnvironmentID: id, Label: label, URLs: addresses.origins, Access: rawString(input, "access"), LinkedAt: stamp, LastReachedAt: &stamp, ExpiresAt: iso(time.UnixMilli(now + int64(issued["expires_in"].(float64)*1000)))}
	if err := s.storePeer(ctx, link, rawString(issued, "access_token")); err != nil {
		return nil, false, err
	}
	return link, false, nil
}

func (s *Server) storePeer(ctx context.Context, link *peerLink, token string) error {
	name := "peer-link-" + hex.EncodeToString(peerRandom(16))
	path := s.slotPath(name)
	err := os.MkdirAll(filepath.Dir(path), 0700)
	if err == nil {
		err = installSecretFile(path, []byte(token))
	}
	if err != nil {
		return peerStorageError(namedCause("SecretStoreSetError", "Failed to write secret "+name+".", fileCause(err, "write", path)))
	}
	var previous string
	err = func() error {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		err = tx.QueryRowContext(ctx, "SELECT secret_name FROM peer_environment_links WHERE environment_id=?", link.EnvironmentID).Scan(&previous)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO peer_environment_links(environment_id,secret_name,label,urls_json,access,linked_at,expires_at,last_reached_at,last_error,fenced)
		VALUES (?,?,?,?,?,?,?,?,NULL,1) ON CONFLICT(environment_id) DO UPDATE SET secret_name=excluded.secret_name,label=excluded.label,urls_json=excluded.urls_json,access=excluded.access,linked_at=excluded.linked_at,expires_at=excluded.expires_at,last_reached_at=excluded.last_reached_at,last_error=NULL,fenced=1`, link.EnvironmentID, name, link.Label, jsJSON(link.URLs), link.Access, link.LinkedAt, link.ExpiresAt, link.LinkedAt)
		if err != nil {
			return err
		}
		return tx.Commit()
	}()
	if err != nil {
		os.Remove(path)
		return peerStorageError(sqliteFailure(err))
	}
	if previous != "" && !strings.ContainsAny(previous, "/\\\x00") {
		os.Remove(s.slotPath(previous))
	}
	return nil
}
