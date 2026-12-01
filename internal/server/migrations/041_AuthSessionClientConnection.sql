-- if missing auth_sessions client_surface
ALTER TABLE auth_sessions
      ADD COLUMN client_surface TEXT;
-- end if

-- if missing auth_sessions client_app_version
ALTER TABLE auth_sessions
      ADD COLUMN client_app_version TEXT;
-- end if
