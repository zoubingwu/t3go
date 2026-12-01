-- if missing projection_threads settled_override
ALTER TABLE projection_threads
      ADD COLUMN settled_override TEXT;
-- end if

-- if missing projection_threads settled_at
ALTER TABLE projection_threads
      ADD COLUMN settled_at TEXT;
-- end if
