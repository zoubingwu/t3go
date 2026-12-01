-- if missing projection_threads unsettled_at
ALTER TABLE projection_threads
      ADD COLUMN unsettled_at TEXT;
-- end if
