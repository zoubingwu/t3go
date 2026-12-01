WITH RECURSIVE shown(thread_id) AS (
  SELECT thread_id FROM orchestration_v2_projection_threads WHERE deleted_at IS NULL
  UNION
  SELECT transfer.source_thread_id
  FROM orchestration_v2_projection_context_transfers AS transfer
  JOIN orchestration_v2_projection_threads AS target
    ON target.thread_id = transfer.target_thread_id
  WHERE transfer.type = 'merge_back' AND transfer.status = 'pending'
    AND target.deleted_at IS NULL
  UNION
  SELECT json_extract(fork.payload_json, '$.forkedFrom.threadId')
  FROM shown
  JOIN orchestration_v2_projection_threads AS fork ON fork.thread_id = shown.thread_id
  WHERE json_extract(fork.payload_json, '$.forkedFrom.type') = 'run'
)
SELECT thread.thread_id FROM orchestration_v2_projection_threads AS thread
WHERE thread.deleted_at IS NOT NULL
AND thread.thread_id NOT IN (SELECT thread_id FROM shown WHERE thread_id IS NOT NULL)
-- Earlier effects still read the thread; a later purge or sweep takes it.
AND NOT EXISTS (
  SELECT 1 FROM orchestration_v2_effect_outbox AS effect
  WHERE effect.thread_id = thread.thread_id
    AND effect.status IN ('pending', 'running')
    -- Title generation has its own lane and needs nothing the purge removes.
    AND effect.effect_type NOT IN ('thread-content.purge', 'thread-title.generate')
)
-- A live parent settles its delegated task from this child's runs.
AND NOT EXISTS (
  SELECT 1 FROM orchestration_v2_projection_subagents AS task
  JOIN orchestration_v2_projection_threads AS parent ON parent.thread_id = task.thread_id
  WHERE task.child_thread_id = thread.thread_id
    AND task.status IN ('idle', 'pending', 'running', 'waiting')
    AND parent.deleted_at IS NULL
)
AND (
  thread.title <> 'Deleted thread'
  OR EXISTS (
    SELECT 1 FROM orchestration_events
      INDEXED BY idx_orchestration_events_agent_stream_sequence
    WHERE application_event_version = 2
      AND aggregate_kind = 'thread'
      AND stream_id = thread.thread_id
      AND event_type IN ('thread.created', 'thread.deleted')
      AND json_extract(payload_json, '$.title') IS NOT 'Deleted thread'
  )
  OR json_type(thread.payload_json, '$.guestShare') IS NOT NULL
  OR EXISTS (
    SELECT 1 FROM orchestration_events
      INDEXED BY idx_orchestration_events_agent_stream_sequence
    WHERE application_event_version = 2
      AND aggregate_kind = 'thread'
      AND stream_id = thread.thread_id
      AND event_type NOT IN ('thread.created', 'thread.deleted')
      AND NOT (
        event_type = 'run.updated'
        AND json_extract(payload_json, '$.status') = 'running'
      )
  )
  OR EXISTS (
    SELECT 1 FROM orchestration_v2_effect_outbox AS effect
    WHERE effect.thread_id = thread.thread_id
      AND effect.effect_type <> 'thread-content.purge'
      AND (
        effect.status IN ('succeeded', 'cancelled')
        OR (effect.status = 'failed' AND effect.last_error IS NOT NULL)
      )
  )
  /* Check the conversation tables for a previously interrupted purge. */
  {{content}}
)
