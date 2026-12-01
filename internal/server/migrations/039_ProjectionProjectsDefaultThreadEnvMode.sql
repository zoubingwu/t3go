-- if missing projection_projects default_thread_env_mode
ALTER TABLE projection_projects
      ADD COLUMN default_thread_env_mode TEXT;
-- end if
