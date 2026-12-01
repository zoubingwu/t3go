-- if missing projection_threads pin_order_key
ALTER TABLE projection_threads
      ADD COLUMN pin_order_key TEXT;
-- end if
