-- try alter
ALTER TABLE projection_threads
    ADD COLUMN latest_user_message_at TEXT;
-- end try

-- try alter
ALTER TABLE projection_threads
    ADD COLUMN pending_approval_count INTEGER NOT NULL DEFAULT 0;
-- end try

-- try alter
ALTER TABLE projection_threads
    ADD COLUMN pending_user_input_count INTEGER NOT NULL DEFAULT 0;
-- end try

-- try alter
ALTER TABLE projection_threads
    ADD COLUMN has_actionable_proposed_plan INTEGER NOT NULL DEFAULT 0;
-- end try
