-- if missing auth_pairing_links requires_connect_approval
ALTER TABLE auth_pairing_links
      ADD COLUMN requires_connect_approval INTEGER NOT NULL DEFAULT 0;
-- end if

-- if missing auth_pairing_links requested_client_json
ALTER TABLE auth_pairing_links
      ADD COLUMN requested_client_json TEXT;
-- end if

-- if missing auth_sessions proof_key_thumbprint
ALTER TABLE auth_sessions
      ADD COLUMN proof_key_thumbprint TEXT;
-- end if

CREATE TABLE IF NOT EXISTS auth_connect_devices (
      proof_key_thumbprint TEXT PRIMARY KEY,
      client_json TEXT,
      approved_at TEXT NOT NULL
    );
