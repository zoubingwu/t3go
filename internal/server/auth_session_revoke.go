package server

import (
	"context"
	"database/sql"
)

func (s *Server) revokeClientSession(ctx context.Context, current, target string) (bool, error) {
	return s.revokeSessions(ctx, current, target, nil)
}

func (s *Server) revokeDevice(ctx context.Context, key string) (bool, error) {
	return s.revokeSessions(ctx, "", "", &key)
}

func (s *Server) revokeSessions(ctx context.Context, current, target string, targetKey *string) (bool, error) {
	s.accessWrites.Lock()
	defer s.accessWrites.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var callerKey *string
	if targetKey == nil {
		err = tx.QueryRowContext(ctx, `SELECT (SELECT proof_key_thumbprint FROM auth_sessions WHERE session_id=?),(SELECT proof_key_thumbprint FROM auth_sessions WHERE session_id=?)`, target, current).Scan(&targetKey, &callerKey)
		if err != nil {
			return false, err
		}
	}
	predicate, key := "session_id=?", target
	stamp := now()
	var removed int64
	var links []string
	if targetKey != nil && (callerKey == nil || *callerKey != *targetKey) {
		predicate, key = "proof_key_thumbprint=?", *targetKey
		if links, err = changedIDs(ctx, tx, `UPDATE auth_pairing_links SET revoked_at=? WHERE proof_key_thumbprint=? AND consumed_at IS NULL AND revoked_at IS NULL RETURNING id`, stamp, key); err != nil {
			return false, err
		}
		res, err := tx.ExecContext(ctx, "DELETE FROM auth_connect_devices WHERE proof_key_thumbprint=?", key)
		if err != nil {
			return false, err
		}
		removed, err = res.RowsAffected()
		if err != nil {
			return false, err
		}
	}
	n, err := s.commitSessionRevocations(ctx, tx, stamp, predicate, key, links, removed > 0)
	return removed > 0 || n > 0, err
}

func (s *Server) revokeOtherClients(ctx context.Context, current string) (int, error) {
	s.accessWrites.Lock()
	clear(s.mcpCodes)
	defer s.accessWrites.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var keep *string
	if err = tx.QueryRowContext(ctx, "SELECT proof_key_thumbprint FROM auth_sessions WHERE session_id=?", current).Scan(&keep); err != nil {
		return 0, err
	}
	stamp := now()
	links, err := changedIDs(ctx, tx, `UPDATE auth_pairing_links SET revoked_at=? WHERE consumed_at IS NULL AND revoked_at IS NULL AND (proof_key_thumbprint IS NULL OR proof_key_thumbprint IS NOT ?) RETURNING id`, stamp, keep)
	if err != nil {
		return 0, err
	}
	devices, err := tx.ExecContext(ctx, "DELETE FROM auth_connect_devices WHERE proof_key_thumbprint IS NOT ?", keep)
	if err != nil {
		return 0, err
	}
	n, err := devices.RowsAffected()
	if err != nil {
		return 0, err
	}
	return s.commitSessionRevocations(ctx, tx, stamp, "session_id<>?", current, links, n > 0)
}

func (s *Server) commitSessionRevocations(ctx context.Context, tx *sql.Tx, stamp, predicate, key string, links []string, devicesChanged bool) (int, error) {
	ids, err := changedIDs(ctx, tx, "UPDATE auth_sessions SET revoked_at=? WHERE revoked_at IS NULL AND "+predicate+" RETURNING session_id", stamp, key)
	if err != nil {
		return 0, err
	}
	if err = tx.Commit(); err != nil {
		return 0, err
	}
	for _, id := range links {
		s.publishAccess(pairingRemoved(id))
	}
	if devicesChanged {
		s.publishAccess(accessChange{kind: "snapshot"})
	}
	s.endSessions(ids)
	return len(ids), nil
}

func changedIDs(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Server) endSessions(ids []string) {
	for _, id := range ids {
		s.publishAccess(clientRemoved(id))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		for c := range s.connections[id] {
			c.Close()
		}
	}
}
