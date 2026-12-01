package server

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"
)

type resolvedPeer struct {
	origin, token, label string
	capabilities         object
}

func (s *Server) resolvePeer(ctx context.Context, link peerLink) (resolvedPeer, error) {
	var p resolvedPeer
	if expires, _ := legacyTime(link.ExpiresAt); expires <= time.Now().UnixMilli() {
		return p, peerFailure("expired", "The link to "+link.Label+" expired. Link it again with a new pairing code from "+link.Label+".")
	}
	if strings.ContainsAny(link.secretName, "/\\\x00") {
		return p, peerStorageError(namedCause("SecretStoreNameError", "Refused secret "+jsJSON(link.secretName)+": a secret name cannot contain a path separator.", nil))
	}
	path := s.slotPath(link.secretName)
	token, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		var exists bool
		err = s.exportReaders.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM peer_environment_links WHERE environment_id=?)", link.EnvironmentID).Scan(&exists)
		if err != nil {
			return p, peerStorageError(sqliteFailure(err))
		}
		if !exists {
			return p, peerFailure("unknown_link", "This environment is not linked to "+link.EnvironmentID+". t3_environment_links lists the linked ones.")
		}
		return p, peerFailure("unknown_link", "The link to "+link.Label+" lost its credential. Link it again.")
	}
	if err != nil {
		return p, peerStorageError(namedCause("SecretStoreReadError", "Failed to read secret "+link.secretName+".", fileCause(err, "open", path)))
	}
	origin, desc := firstAnsweringPeer(ctx, link.EnvironmentID, link.URLs, nil)
	if desc == nil {
		return p, peerFailure("unreachable", link.Label+" did not answer at "+strings.Join(link.URLs, ", ")+".")
	}
	caps := asObject(desc["capabilities"])
	if caps["linkFence"] != true || caps["mcpModeLimitHeader"] != true {
		return p, peerFailure("incompatible", link.Label+" runs a T3 Code version that cannot keep a linked agent's limits. Update it, then link again.")
	}
	label := rawString(desc, "label")
	if label != link.Label {
		_, _ = s.db.ExecContext(ctx, "UPDATE peer_environment_links SET label=? WHERE environment_id=?", label, link.EnvironmentID)
	}
	return resolvedPeer{origin: origin, token: string(token), label: label, capabilities: caps}, nil
}
