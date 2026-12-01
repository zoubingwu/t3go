-- if missing projection_projects project_icon_json
ALTER TABLE projection_projects
      ADD COLUMN project_icon_json TEXT;
-- end if
