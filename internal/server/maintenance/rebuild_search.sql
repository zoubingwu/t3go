INSERT INTO orchestration_v2_message_search (rowid,text)
SELECT m.rowid, replace(replace(COALESCE(m.search_text, json_extract(m.payload_json, '$.text')), '’', ''''), '‘', '''')
FROM orchestration_v2_projection_messages m
WHERE m.streaming = 0
  AND (
    m.role = 'assistant'
    OR (
      m.role = 'user'
      AND COALESCE(json_extract(m.payload_json, '$.createdBy'), 'user') = 'user'
    )
  )
  AND NOT EXISTS (
    SELECT 1 FROM orchestration_v2_projection_threads AS subagent_threads
    WHERE subagent_threads.thread_id = m.thread_id
      AND json_extract(subagent_threads.payload_json, '$.lineage.relationshipToParent') = 'subagent'
  )
  AND CASE
    WHEN substr(json_extract(m.payload_json, '$.text'), 1, 11) = 'Ultrathink:' COLLATE NOCASE
      THEN ltrim(substr(json_extract(m.payload_json, '$.text'), 12), ?)
    ELSE json_extract(m.payload_json, '$.text')
  END COLLATE BINARY <> '[User attached one or more files without additional text. Respond using the conversation context and the attached files.]'
  AND json_extract(m.payload_json, '$.text') IS NOT NULL
