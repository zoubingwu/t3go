-- if missing projection_threads linked_pull_request_json
ALTER TABLE projection_threads
      ADD COLUMN linked_pull_request_json TEXT;
-- end if
