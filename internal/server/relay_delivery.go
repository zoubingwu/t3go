package server

import (
	"errors"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// A relay may retry a delivery long after the sender went offline. Only its signed
// proof binds the delivery ID and original receipt time to this environment and hook.
func (s *Server) relayDeliveryID(headers http.Header, hookID string) string {
	proof, id, received := headers.Get("x-t3-relay-delivery"), headers.Get("x-t3-relay-delivery-id"), headers.Get("x-t3-relay-received-at")
	if proof == "" || id == "" || received == "" {
		return ""
	}
	read := func(name string) ([]byte, error) { return os.ReadFile(filepath.Join(s.dir, "secrets", name+".bin")) }
	rawKey, err := read("cloud-mint-ed25519-public-key")
	if err != nil {
		return ""
	}
	key, err := jwt.ParseEdPublicKeyFromPEM([]byte(strings.TrimSpace(strings.ReplaceAll(string(rawKey), `\n`, "\n"))))
	if err != nil {
		return ""
	}
	issuer, err := read("cloud-relay-issuer")
	if errors.Is(err, os.ErrNotExist) {
		issuer, err = read("cloud-relay-url")
	}
	if err != nil {
		return ""
	}
	expectedIssuer := strings.TrimRight(strings.TrimSpace(string(issuer)), "/")
	if expectedIssuer == "" {
		return ""
	}
	at := time.Now().Truncate(time.Second)
	claims := jwt.MapClaims{}
	typ := "t3-relay-hook-delivery+jwt"
	_, err = jwt.ParseWithClaims(proof, claims, func(t *jwt.Token) (any, error) {
		media := strings.ToLower(rawString(t.Header, "typ"))
		_, critical := t.Header["crit"]
		_, rawPayload := t.Header["b64"]
		if critical || rawPayload || (media != typ && media != "application/"+typ) {
			return nil, errors.New("unsupported relay proof header")
		}
		return key, nil
	}, jwt.WithValidMethods([]string{"EdDSA"}), jwt.WithIssuer(expectedIssuer), jwt.WithAudience("t3-env:"+s.id), jwt.WithExpirationRequired(), jwt.WithIssuedAt(), jwt.WithLeeway(time.Minute), jwt.WithTimeFunc(func() time.Time { return at }))
	if err != nil {
		return ""
	}
	iat, ok := claims["iat"].(float64)
	exp, _ := claims["exp"].(float64)
	if !ok || math.Trunc(iat) != iat || math.Trunc(exp) != exp || float64(at.Unix())-iat > 25*3600+60 {
		return ""
	}
	if _, ok := claims["aud"].(string); !ok {
		return ""
	}
	field := func(name string) string { v, _ := claims[name].(string); return strings.TrimSpace(v) }
	if field("sub") == "" || field("jti") == "" || field("deliveryId") != id || field("receivedAt") != received || field("environmentId") != s.id || field("hookId") != hookID {
		return ""
	}
	return id
}
