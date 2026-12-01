-- if missing projection_threads branch_pull_request_json
ALTER TABLE projection_threads
      ADD COLUMN branch_pull_request_json TEXT;
-- end if
