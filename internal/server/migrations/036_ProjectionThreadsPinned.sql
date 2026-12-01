-- if missing projection_threads pinned_at
ALTER TABLE projection_threads
      ADD COLUMN pinned_at TEXT;
-- end if
