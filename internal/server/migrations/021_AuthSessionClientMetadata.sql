-- if missing auth_pairing_links label
ALTER TABLE auth_pairing_links
      ADD COLUMN label TEXT;
-- end if

-- if missing auth_sessions client_label
ALTER TABLE auth_sessions
      ADD COLUMN client_label TEXT;
-- end if

-- if missing auth_sessions client_ip_address
ALTER TABLE auth_sessions
      ADD COLUMN client_ip_address TEXT;
-- end if

-- if missing auth_sessions client_user_agent
ALTER TABLE auth_sessions
      ADD COLUMN client_user_agent TEXT;
-- end if

-- if missing auth_sessions client_device_type
ALTER TABLE auth_sessions
      ADD COLUMN client_device_type TEXT NOT NULL DEFAULT 'unknown';
-- end if

-- if missing auth_sessions client_os
ALTER TABLE auth_sessions
      ADD COLUMN client_os TEXT;
-- end if

-- if missing auth_sessions client_browser
ALTER TABLE auth_sessions
      ADD COLUMN client_browser TEXT;
-- end if
