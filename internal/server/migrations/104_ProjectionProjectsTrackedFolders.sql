-- if missing projection_projects tracked_folders_json
ALTER TABLE projection_projects
    ADD COLUMN tracked_folders_json TEXT NOT NULL DEFAULT '[]';
-- end if
