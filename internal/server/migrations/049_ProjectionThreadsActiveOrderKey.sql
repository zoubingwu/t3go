-- if missing projection_threads active_order_key
ALTER TABLE projection_threads
      ADD COLUMN active_order_key TEXT;
-- end if
