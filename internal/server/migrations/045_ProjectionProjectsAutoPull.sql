-- if missing projection_projects auto_pull
ALTER TABLE projection_projects
      ADD COLUMN auto_pull INTEGER NOT NULL DEFAULT 0;
-- end if
