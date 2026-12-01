-- if missing projection_threads auto_settle_disabled_at
ALTER TABLE projection_threads
      ADD COLUMN auto_settle_disabled_at TEXT;
-- end if
