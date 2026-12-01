-- if missing projection_projects favicon_path
ALTER TABLE projection_projects
      ADD COLUMN favicon_path TEXT;
-- end if
