-- if missing auth_sessions last_connected_at
ALTER TABLE auth_sessions
      ADD COLUMN last_connected_at TEXT;
-- end if
