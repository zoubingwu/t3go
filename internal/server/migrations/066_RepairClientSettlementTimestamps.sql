-- query sweeps
WITH
    legacy_settlements AS (
      SELECT
        stream_id AS thread_id,
        occurred_at,
        unixepoch(occurred_at, 'subsec') AS occurred_seconds
      FROM orchestration_events
      WHERE aggregate_kind = 'thread'
        AND event_type = 'thread.settled'
        AND actor_kind = 'client'
        AND application_event_version = 1
        AND json_type(payload_json, '$.settledAt') = 'text'
        AND json_extract(payload_json, '$.settledAt') = occurred_at
        AND json_extract(metadata_json, '$.origin.appVersion') IN ('0.0.35', '0.0.36', '0.0.37', '0.0.38')
        AND julianday(occurred_at) < julianday('2026-09-05T00:00:00.000Z')
    ),
    ordered AS (
      SELECT
        thread_id,
        occurred_at,
        occurred_seconds,
        occurred_seconds - LAG(occurred_seconds) OVER (ORDER BY occurred_seconds, thread_id)
          AS gap_seconds
      FROM legacy_settlements
    ),
    clustered AS (
      SELECT
        thread_id,
        occurred_at,
        occurred_seconds,
        SUM(CASE WHEN gap_seconds IS NULL OR gap_seconds > 30 THEN 1 ELSE 0 END)
          OVER (ORDER BY occurred_seconds, thread_id) AS cluster_id
      FROM ordered
    ),
    burst_clusters AS (
      SELECT
        cluster_id,
        COUNT(DISTINCT thread_id) AS distinct_thread_count,
        MAX(occurred_seconds) - MIN(occurred_seconds) AS span_seconds
      FROM clustered
      GROUP BY cluster_id
    ),
    automatic_settlements AS (
      SELECT clustered.thread_id, clustered.occurred_at
      FROM clustered
      JOIN burst_clusters ON burst_clusters.cluster_id = clustered.cluster_id
      WHERE burst_clusters.distinct_thread_count >= 10
        AND burst_clusters.span_seconds <= 120
    )
    SELECT DISTINCT thread_id, occurred_at FROM automatic_settlements
    ORDER BY thread_id, occurred_at;

-- query last_user_message
SELECT created_at FROM projection_thread_messages
        WHERE thread_id = ?1 AND role = 'user'
          AND julianday(created_at) <= julianday(?2)
        ORDER BY julianday(created_at) DESC LIMIT 1;

-- query events
SELECT sequence, event_type, occurred_at,
          json_extract(payload_json, '$.turnId') AS turn_id,
          json_extract(payload_json, '$.createdAt') AS created_at,
          json_extract(payload_json, '$.updatedAt') AS updated_at,
          json_extract(payload_json, '$.completedAt') AS completed_at,
          json_extract(payload_json, '$.role') AS role,
          json_extract(payload_json, '$.streaming') AS streaming,
          json_extract(payload_json, '$.session.status') AS status,
          json_extract(payload_json, '$.session.activeTurnId') AS session_turn_id,
          json_extract(payload_json, '$.session.updatedAt') AS session_updated_at,
          json_extract(payload_json, '$.checkpointTurnCount') AS checkpoint,
          json_extract(payload_json, '$.turnCount') AS turn_count
        FROM orchestration_events INDEXED BY idx_orch_events_stream_sequence
        WHERE aggregate_kind = 'thread' AND stream_id = ?1
          AND application_event_version = 1 AND sequence > ?2
          AND event_type IN (
            'thread.created', 'thread.turn-start-requested', 'thread.session-set',
            'thread.message-sent', 'thread.turn-interrupt-requested',
            'thread.turn-diff-completed', 'thread.reverted'
          )
        ORDER BY sequence LIMIT 500;

-- query repair_v1_thread
UPDATE projection_threads
        SET settled_at = COALESCE(?1, created_at)
        WHERE thread_id = ?2 AND settled_override = 'settled'
          AND settled_at = ?3;

-- query repair_v2_thread
UPDATE orchestration_v2_projection_threads
        SET payload_json = json_set(payload_json, '$.settledAt',
          COALESCE(?1, json_extract(payload_json, '$.createdAt')))
        WHERE thread_id = ?2
          AND json_extract(payload_json, '$.settledOverride') = 'settled'
          AND json_extract(payload_json, '$.settledAt') = ?3;

-- query repair_v2_event
UPDATE orchestration_events
        SET payload_json = json_set(payload_json, '$.settledAt',
          COALESCE(?1, json_extract(payload_json, '$.createdAt'),
            json_extract(payload_json, '$.settledAt')))
        WHERE aggregate_kind = 'thread' AND stream_id = ?2
          AND application_event_version = 2
          AND json_extract(payload_json, '$.settledOverride') = 'settled'
          AND json_extract(payload_json, '$.settledAt') = ?3;
