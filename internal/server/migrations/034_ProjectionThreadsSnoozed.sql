-- if missing projection_threads snoozed_until
ALTER TABLE projection_threads
      ADD COLUMN snoozed_until TEXT;
-- end if

-- if missing projection_threads snoozed_at
ALTER TABLE projection_threads
      ADD COLUMN snoozed_at TEXT;
-- end if
