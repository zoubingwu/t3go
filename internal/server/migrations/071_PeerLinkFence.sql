-- if missing peer_environment_links fenced
ALTER TABLE peer_environment_links ADD COLUMN fenced INTEGER NOT NULL DEFAULT 0;
-- end if

