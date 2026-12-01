-- if missing projection_thread_messages context_json
ALTER TABLE projection_thread_messages
      ADD COLUMN context_json TEXT;
-- end if
