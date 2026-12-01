package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
)

type accessChange struct {
	kind    string
	payload object
}
type accessSubscription struct {
	ready   chan struct{}
	pending []accessChange
}

func (s *Server) publishAccess(changes ...accessChange) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for q := range s.accessSubs {
		q.pending = append(q.pending, changes...)
		select {
		case q.ready <- struct{}{}:
		default:
		}
	}
}

func pairingRemoved(id string) accessChange {
	return accessChange{"pairingLinkRemoved", object{"id": id}}
}
func clientRemoved(id string) accessChange {
	return accessChange{"clientRemoved", object{"sessionId": id}}
}

func (s *Server) publishSessionState(id string, includeRemoval bool) {
	s.mu.Lock()
	connected := len(s.connections[id]) > 0
	watched := len(s.accessSubs) > 0
	s.mu.Unlock()
	if !watched {
		return
	}
	v, err := scanSession(s.db.QueryRow(sessionColumns+` FROM auth_sessions WHERE session_id=? AND revoked_at IS NULL AND (? OR expires_at>?)`, id, connected, now()))
	if err != nil {
		if includeRemoval && errors.Is(err, sql.ErrNoRows) {
			s.publishAccess(clientRemoved(id))
		}
		return
	}
	v.Connected = connected
	s.publishAccess(accessChange{"clientUpserted", v.accessPayload("")})
}

func (c *socket) streamAccess(ctx context.Context, f rpcFrame, acks <-chan struct{}) {
	if !c.allowed(f.ID, "access:read") {
		return
	}
	q := &accessSubscription{ready: make(chan struct{}, 1)}
	c.mu.Lock()
	if c.accessSubs == nil {
		c.accessSubs = map[*accessSubscription]bool{}
	}
	c.accessSubs[q] = true
	c.mu.Unlock()
	defer func() { c.mu.Lock(); delete(c.accessSubs, q); c.mu.Unlock() }()

	var revision int64
	batch := []accessChange{{kind: "snapshot"}}
	for {
		for i, change := range batch {
			batch[i] = accessChange{}
			if ctx.Err() != nil {
				return
			}
			payload := change.payload
			switch change.kind {
			case "snapshot":
				var err error
				payload, err = c.accessSnapshot(ctx, c.session.ID)
				if err != nil {
					if ctx.Err() == nil {
						c.fail(f.ID, object{"_tag": "Fail", "error": object{"_tag": "AuthAccessStreamError", "message": err.Error()}})
					}
					return
				}
			case "clientUpserted":
				payload = maps.Clone(payload)
				payload["current"] = payload["sessionId"] == c.session.ID
			}
			revision++
			event, err := encodeAccessEvent(change.kind, revision, payload)
			if err != nil {
				c.fail(f.ID, object{"_tag": "Die", "defect": err.Error()})
				return
			}
			// Acknowledgements apply only to a chunk currently in flight.
			select {
			case <-acks:
			default:
			}
			if c.write(object{"_tag": "Chunk", "requestId": f.ID, "values": []any{event}}) != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-acks:
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-q.ready:
			c.mu.Lock()
			batch, q.pending = q.pending, nil
			c.mu.Unlock()
		}
	}
}

func encodeAccessEvent(kind string, revision int64, payload object) (any, error) {
	// Use the release wire schema here. CLI listings preserve the stored
	// strings, while RPC serialization trims them and rejects blank fields.
	raw, err := json.Marshal(object{"version": 1, "revision": revision, "type": kind, "payload": payload})
	if err != nil {
		return nil, err
	}
	var wire object
	if err = json.Unmarshal(raw, &wire); err != nil {
		return nil, err
	}
	shape := storageContracts.Roots["AuthAccessStreamEvent"]
	out, ok := decodeStoredShape(shape, wire, "")
	if !ok {
		return nil, fmt.Errorf("Failed to encode response for RPC %q: %w", "subscribeAuthAccess", settingShapeError(shape, wire, "[0]"))
	}
	return out, nil
}
