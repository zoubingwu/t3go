-- if missing auth_pairing_links connect_denied
ALTER TABLE auth_pairing_links
      ADD COLUMN connect_denied INTEGER NOT NULL DEFAULT 0;
-- end if
