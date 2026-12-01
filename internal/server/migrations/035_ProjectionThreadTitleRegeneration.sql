-- if missing projection_threads title_regeneration_request_id
ALTER TABLE projection_threads
      ADD COLUMN title_regeneration_request_id TEXT;
-- end if

-- if missing projection_threads title_regeneration_started_at
ALTER TABLE projection_threads
      ADD COLUMN title_regeneration_started_at TEXT;
-- end if
