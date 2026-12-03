package server

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
)

const guestTTL = 24 * time.Hour
const guestCookiePrefix = "t3_guest_"

var guestAccessMessages = map[string]string{
	"unavailable":      "This item is not available.",
	"empty":            "Write a message or attach a file.",
	"busy":             "Wait for the owner to answer your earlier messages.",
	"files_busy":       "Wait for the owner to answer your earlier messages before you attach more files.",
	"too_many_files":   "Attach up to 4 files to a message.",
	"too_large":        "Attached files can total up to 10 MB per message.",
	"unsupported_file": "This file cannot be attached. Images must be PNG, JPEG, GIF, or WebP.",
	"stale_page":       "This page is for an older guest link. Reload it to continue.",
	"invalid":          "This guest link is not valid.",
	"inactive":         "This guest link is no longer active.",
	"used":             "This guest link was already used.",
	"rejected":         "The owner's server rejected this request.",
}
var guestNameBreak = regexp.MustCompile(`[\p{Cc}\p{Zl}\p{Zp}\x{061C}\x{200E}\x{200F}\x{202A}-\x{202E}\x{2066}-\x{2069}]`)

type guestClaims struct {
	Kind   string `json:"kind"`
	Thread string `json:"threadId"`
	Share  string `json:"shareId"`
}

func guestShareExpired(share object, at time.Time) bool {
	end, err := time.Parse(time.RFC3339Nano, rawString(share, "expiresAt"))
	return err != nil || !at.Before(end)
}

func (s *Server) guestEnabled() bool {
	settings, err := s.settings()
	return err == nil && settings["guestSharingEnabled"] == true
}

func (s *Server) guestMAC(payload string, invite bool) ([]byte, error) {
	key, err := s.guestKey.load(filepath.Join(s.dir, "secrets", "guest-share-signing-key.bin"))
	if err != nil {
		return nil, err
	}
	if invite {
		return assetMAC(key, "guest-invite:"+payload)[:16], nil
	}
	return assetMAC(key, payload), nil
}

func guestCommand(kind, thread, share string) object {
	return object{"type": "thread.guest-share." + kind, "commandId": "server:guest-share:" + kind + ":" + uuid.NewString(), "threadId": thread, "shareId": share}
}

func (s *Server) guestThread(ctx context.Context, id string) (object, error) {
	var raw []byte
	if err := s.exportReaders.QueryRowContext(ctx, "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id=?", id).Scan(&raw); err != nil {
		return nil, err
	}
	thread, _ := decodeStoredJSON("OrchestrationV2AppThreadJson", raw).(object)
	if thread == nil {
		return nil, &projectionSchemaError{"OrchestrationV2AppThreadJson", raw}
	}
	return thread, nil
}

func (s *Server) createGuestShare(ctx context.Context, thread string) (object, error) {
	fail := func(reason string) (object, error) {
		return nil, &rpcFailure{object{"_tag": "GuestShareCreateError", "reason": reason}}
	}
	if !s.guestEnabled() {
		return fail("disabled")
	}
	host := s.connectorHostname(ctx)
	if host == "" {
		return fail("connect_unavailable")
	}
	var raw [16]byte
	rand.Read(raw[:])
	share := base64.RawURLEncoding.EncodeToString(raw[:])
	cmd := guestCommand("open", thread, share)
	cmd["host"], cmd["expiresAt"] = host, iso(time.Now().Add(guestTTL))
	if _, err := s.changeThreadSidebar(cmd); err != nil {
		return fail("thread_unavailable")
	}
	record, err := s.guestThread(ctx, thread)
	if err != nil {
		return fail("read_failed")
	}
	state := asObject(record["guestShare"])
	if state["id"] != share {
		return fail("changed")
	}
	sig, err := s.guestMAC(share, true)
	if err != nil {
		return nil, err
	}
	return object{"url": "https://" + host + "/guest#" + share + "." + base64.RawURLEncoding.EncodeToString(sig), "share": state}, nil
}

func decodeGuestBase64(input string) ([]byte, error) {
	if strings.Contains(input, "=") {
		return base64.URLEncoding.DecodeString(input)
	}
	return base64.RawURLEncoding.DecodeString(input)
}

func (s *Server) authorizeGuest(ctx context.Context, token string, invite bool) (guestClaims, string) {
	var claims guestClaims
	payload, sig, ok := strings.Cut(token, ".")
	if !ok || payload == "" || sig == "" || strings.Contains(sig, ".") {
		return claims, "invalid"
	}
	tag, err := decodeGuestBase64(sig)
	if err != nil {
		return claims, "invalid"
	}
	mac, err := s.guestMAC(payload, invite)
	if err != nil || !hmac.Equal(mac, tag) {
		return claims, "invalid"
	}
	if invite {
		claims.Kind, claims.Share = "session", payload
		err = s.exportReaders.QueryRowContext(ctx, "SELECT thread_id FROM orchestration_v2_projection_threads WHERE json_extract(payload_json,'$.guestShare.id')=? LIMIT 1", payload).Scan(&claims.Thread)
		if errors.Is(err, sql.ErrNoRows) {
			return claims, "invalid"
		}
		if err != nil {
			return claims, "inactive"
		}
	} else {
		raw, err := decodeGuestBase64(payload)
		if err != nil || json.Unmarshal(raw, &claims) != nil || claims.Kind != "session" || claims.Thread == "" || claims.Share == "" {
			return claims, "invalid"
		}
	}
	thread, err := s.guestThread(ctx, claims.Thread)
	share := asObject(thread["guestShare"])
	if err != nil || !s.guestEnabled() || share["id"] != claims.Share || thread["archivedAt"] != nil || thread["deletedAt"] != nil || guestShareExpired(share, time.Now()) || !invite && share["guestName"] == nil || s.connectorHostname(ctx) != share["host"] {
		return claims, "inactive"
	}
	return claims, ""
}

func guestError(w http.ResponseWriter, reason string) {
	status := http.StatusConflict
	switch reason {
	case "invalid", "inactive", "unavailable":
		status = http.StatusForbidden
	case "empty", "too_many_files", "too_large", "unsupported_file":
		status = http.StatusBadRequest
	}
	response(w, status, object{"reason": reason, "message": guestAccessMessages[reason]})
}
func readGuestJSON(w http.ResponseWriter, r *http.Request) object {
	const limit = 64 << 10
	if r.ContentLength > limit {
		return nil
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	var fields object
	if err != nil || json.Unmarshal(raw, &fields) != nil {
		return nil
	}
	return fields
}
func guestBadRequest(w http.ResponseWriter) {
	response(w, 400, object{"reason": "invalid", "message": "The request was not valid."})
}
func (s *Server) guestRedeem(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	fields := readGuestJSON(w, r)
	credential := strings.Trim(rawString(fields, "credential"), jsWhitespace)
	name := strings.Trim(rawString(fields, "name"), jsWhitespace)
	if credential == "" || name == "" || jsLength(name) > 40 || guestNameBreak.MatchString(name) {
		guestBadRequest(w)
		return
	}
	claims, reason := s.authorizeGuest(r.Context(), credential, true)
	if reason != "" {
		guestError(w, reason)
		return
	}
	cmd := guestCommand("redeem", claims.Thread, claims.Share)
	cmd["guestName"] = name
	if reason := s.dispatchGuest(cmd); reason != "" {
		guestError(w, reason)
		return
	}
	data, err := encodeJSON(claims, false)
	if err != nil {
		http.Error(w, "", 500)
		return
	}
	payload := base64.RawURLEncoding.EncodeToString(data)
	mac, err := s.guestMAC(payload, false)
	if err != nil {
		http.Error(w, "", 500)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: guestCookiePrefix + claims.Share, Value: payload + "." + base64.RawURLEncoding.EncodeToString(mac), HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode, Path: "/api/guest", MaxAge: int(guestTTL.Seconds())})
	w.WriteHeader(204)
}

func (s *Server) dispatchGuest(cmd object) string {
	_, err := s.changeThreadSidebar(cmd)
	if err == nil {
		return ""
	}
	var failure *rpcFailure
	if errors.As(err, &failure) {
		cause := rawString(asObject(failure.value["cause"]), "cause")
		for _, key := range []string{"used", "inactive", "busy", "files_busy"} {
			if cause == guestAccessMessages[key] {
				return key
			}
		}
	}
	return "rejected"
}

func (s *Server) guestSessionToken(r *http.Request) string {
	if !s.cookieOriginAllowed(r) {
		return ""
	}
	if share := r.URL.Query().Get("share"); share != "" {
		if cookie, err := r.Cookie(guestCookiePrefix + share); err == nil {
			return cookie.Value
		}
	}
	return ""
}

func (s *Server) guestSession(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if _, reason := s.authorizeGuest(r.Context(), s.guestSessionToken(r), false); reason != "" {
		guestError(w, reason)
		return
	}
	w.WriteHeader(204)
}
