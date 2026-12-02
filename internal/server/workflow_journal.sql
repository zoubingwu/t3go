-- Final SQLite message journal used by the v0.1.13 workflow runtime.
CREATE TABLE IF NOT EXISTS "cluster_migrations" (
  migration_id integer PRIMARY KEY NOT NULL,
  created_at datetime NOT NULL DEFAULT current_timestamp,
  name VARCHAR(255) NOT NULL
);
CREATE TABLE IF NOT EXISTS "cluster_messages" (
  id INTEGER PRIMARY KEY,
  message_id TEXT,
  shard_id TEXT NOT NULL,
  entity_type TEXT NOT NULL,
  entity_id TEXT NOT NULL,
  kind INTEGER NOT NULL,
  tag TEXT,
  payload TEXT,
  headers TEXT,
  trace_id TEXT,
  span_id TEXT,
  sampled BOOLEAN,
  processed BOOLEAN NOT NULL DEFAULT FALSE,
  request_id INTEGER NOT NULL,
  reply_id INTEGER,
  last_reply_id INTEGER,
  last_read TEXT,
  deliver_at INTEGER,
  UNIQUE (message_id)
);
CREATE TABLE IF NOT EXISTS "cluster_replies" (
  id INTEGER PRIMARY KEY,
  kind INTEGER,
  request_id INTEGER NOT NULL,
  payload TEXT NOT NULL,
  sequence INTEGER,
  acked BOOLEAN NOT NULL DEFAULT FALSE,
  UNIQUE (request_id, kind),
  UNIQUE (request_id, sequence)
);
CREATE INDEX IF NOT EXISTS "cluster_messages_shard_idx"
ON "cluster_messages" (shard_id, processed, last_read, deliver_at);
CREATE INDEX IF NOT EXISTS "cluster_messages_request_id_idx"
ON "cluster_messages" (request_id);
CREATE INDEX IF NOT EXISTS "cluster_replies_request_lookup_idx"
ON "cluster_replies" (request_id, kind, acked);
CREATE INDEX IF NOT EXISTS "cluster_messages_retention_idx" ON "cluster_messages" (entity_type, processed, last_reply_id);
INSERT OR IGNORE INTO cluster_migrations(migration_id,name) VALUES
  (1,'create_tables'),
  (2,'entity_type_size'),
  (3,'pg_messages_rowid_index'),
  (4,'mssql_lookup_indexes'),
  (5,'retention_index');
