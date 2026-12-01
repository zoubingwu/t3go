-- query threads
SELECT thread_id, json_extract(payload_json, '$.linkedPullRequest') AS linked_pull_request_json,
        updated_at
      FROM orchestration_v2_projection_threads
      WHERE thread_id > ?1
        AND json_valid(payload_json)
        AND json_type(payload_json, '$.pullRequests') IS NULL
        AND json_type(payload_json, '$.linkedPullRequest') = 'object'
      ORDER BY thread_id
      LIMIT 500;

-- query update_thread
UPDATE orchestration_v2_projection_threads
        SET payload_json = json_set(payload_json, '$.pullRequests', json(?1))
        WHERE thread_id = ?2;

-- query events
SELECT sequence, json_extract(payload_json, '$.linkedPullRequest') AS linked_pull_request_json,
        json_extract(payload_json, '$.updatedAt') AS updated_at
      FROM orchestration_events
      WHERE sequence > ?1
        AND application_event_version = 2 AND aggregate_kind = 'thread'
        AND event_type LIKE 'thread.%'
        AND json_valid(payload_json)
        AND json_type(payload_json, '$.pullRequests') IS NULL
        AND json_type(payload_json, '$.linkedPullRequest') = 'object'
      ORDER BY sequence
      LIMIT 500;

-- query update_event
UPDATE orchestration_events
        SET payload_json = json_set(payload_json, '$.pullRequests', json(?1))
        WHERE sequence = ?2;
