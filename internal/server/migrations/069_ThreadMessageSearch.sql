CREATE VIRTUAL TABLE orchestration_v2_message_search USING fts5(
      text,
      content = '',
      contentless_delete = 1,
      tokenize = 'trigram remove_diacritics 1'
    );

-- create search triggers

INSERT INTO orchestration_v2_message_search (rowid, text)
    SELECT messages.rowid, replace(replace(json_extract(messages.payload_json, '$.text'), '’', ''''), '‘', '''')
    FROM orchestration_v2_projection_messages AS messages
    WHERE 
  
  messages.streaming = 0
  AND (
    messages.role = 'assistant'
    OR (
      messages.role = 'user'
      AND COALESCE(json_extract(messages.payload_json, '$.createdBy'), 'user') = 'user'
    )
  )
  AND NOT EXISTS (
    SELECT 1 FROM orchestration_v2_projection_threads AS subagent_threads
    WHERE subagent_threads.thread_id = messages.thread_id
      AND json_extract(subagent_threads.payload_json, '$.lineage.relationshipToParent') = 'subagent'
  )

  AND 
  CASE
    WHEN substr(json_extract(messages.payload_json, '$.text'), 1, 11) = 'Ultrathink:' COLLATE NOCASE
      THEN ltrim(substr(json_extract(messages.payload_json, '$.text'), 12), '	
                  　﻿')
    ELSE json_extract(messages.payload_json, '$.text')
  END COLLATE BINARY <> '[User attached one or more files without additional text. Respond using the conversation context and the attached files.]'


      AND json_extract(messages.payload_json, '$.text') IS NOT NULL;
