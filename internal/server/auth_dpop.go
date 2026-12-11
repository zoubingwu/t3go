package server

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4"
)

const (
	dpopMethod     = "dpop-access-token"
	deviceTokenTTL = time.Hour
	pairSessionTTL = 30 * 24 * time.Hour
)

type proofFailure string

func (e proofFailure) Error() string { return string(e) }

type deviceProof struct {
	key string
	jti string
}

func proofHash(value string) string {
	hash := sha256.Sum256([]byte(value))
	return base64.RawURLEncoding.EncodeToString(hash[:])
}

func checkDeviceProof(r *http.Request, raw, expectedKey, token string) (deviceProof, error) {
	var proof deviceProof
	jws, err := jose.ParseSignedCompact(raw, []jose.SignatureAlgorithm{jose.ES256})
	if err != nil {
		return proof, proofFailure("invalid_proof")
	}
	header := jws.Signatures[0].Protected
	key := header.JSONWebKey
	if header.ExtraHeaders[jose.HeaderType] != "dpop+jwt" || key == nil {
		return proof, proofFailure("invalid_proof")
	}
	public, ok := key.Key.(*ecdsa.PublicKey)
	if !ok || public.Curve != elliptic.P256() {
		return proof, proofFailure("invalid_proof")
	}
	payload, err := jws.Verify(public)
	var body struct {
		HTM, HTU, JTI, ATH string
		IAT                *int64
	}
	if err != nil || json.Unmarshal(payload, &body) != nil || body.JTI == "" || body.IAT == nil {
		return proof, proofFailure("invalid_proof")
	}
	thumbprint, err := key.Thumbprint(crypto.SHA256)
	if err != nil {
		return proof, proofFailure("invalid_proof")
	}
	proof = deviceProof{base64.RawURLEncoding.EncodeToString(thumbprint), body.JTI}
	if expectedKey != "" && proof.key != expectedKey {
		return proof, proofFailure("key_mismatch")
	}
	origin := mcpRequestOrigin(r)
	if origin == "" || body.HTU != origin+r.URL.EscapedPath() || !strings.EqualFold(body.HTM, r.Method) {
		return proof, proofFailure("request_mismatch")
	}
	if token != "" && body.ATH != proofHash(token) {
		return proof, proofFailure("token_mismatch")
	}
	now := time.Now().Unix()
	if *body.IAT < now-300 || *body.IAT > now+300 {
		return proof, proofFailure("time_window")
	}
	return proof, nil
}

// Persist the same one-use marker as the official server across restarts.
func (s *Server) consumeDeviceProof(proof deviceProof) error {
	path := s.slotPath("dpop-proof-" + proofHash(proof.key+":"+proof.jti))
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if errors.Is(err, os.ErrExist) {
		return proofFailure("replay")
	}
	if err != nil {
		return err
	}
	return f.Close()
}

func (s *Server) pruneDeviceProofs() {
	dir := filepath.Join(s.dir, "secrets")
	entries, _ := os.ReadDir(dir)
	cutoff := time.Now().Add(-24 * time.Hour)
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "dpop-proof-") || !strings.HasSuffix(name, ".bin") || !entry.Type().IsRegular() {
			continue
		}
		if info, err := entry.Info(); err == nil && info.ModTime().Before(cutoff) {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}

func (s *Server) renewDeviceSession(r *http.Request, token string, proof deviceProof) (claims, error) {
	c, ok := decodeSignedClaims(s.key, token)
	if !ok || c.Kind != "session" || c.Method != dpopMethod || c.Renewable != 1 || c.Key != proof.key || c.Subject != "one-time-token" {
		return claims{}, invalidGrant
	}
	s.accessWrites.Lock()
	defer s.accessWrites.Unlock()
	t := time.Now()
	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		return claims{}, err
	}
	defer tx.Rollback()
	var scopes string
	err = tx.QueryRowContext(r.Context(), `UPDATE auth_sessions SET expires_at=max(expires_at,?)
		WHERE session_id=? AND method=? AND subject=? AND proof_key_thumbprint=? AND revoked_at IS NULL AND expires_at>? RETURNING scopes`,
		iso(t.Add(pairSessionTTL)), c.ID, c.Method, c.Subject, c.Key, iso(t)).Scan(&scopes)
	if errors.Is(err, sql.ErrNoRows) {
		return claims{}, invalidGrant
	}
	if err != nil {
		return claims{}, err
	}
	var held []string
	if err = json.Unmarshal([]byte(scopes), &held); err != nil {
		return claims{}, err
	}
	c.Scopes = slices.DeleteFunc(c.Scopes, func(scope string) bool { return !slices.Contains(held, scope) })
	if err = s.consumeDeviceProof(proof); err != nil {
		return claims{}, err
	}
	if err = tx.Commit(); err != nil {
		return claims{}, err
	}
	s.publishSessionState(c.ID, false)
	c.Issued, c.Expires = t.UnixMilli(), t.Add(deviceTokenTTL).UnixMilli()
	return c, nil
}
