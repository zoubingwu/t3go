-- if missing projection_threads archived_at
ALTER TABLE projection_threads
    ADD COLUMN archived_at TEXT;
-- end if
