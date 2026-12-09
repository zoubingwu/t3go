CREATE TRIGGER orchestration_v2_message_search_insert
      AFTER INSERT ON orchestration_v2_projection_messages
      WHEN 
  
  new.streaming = 0
  AND json_valid(new.payload_json)
  AND (
    new.role = 'assistant'
    OR (
      new.role = 'user'
      AND COALESCE(json_extract(new.payload_json, '$.createdBy'), 'user') = 'user'
    )
  )
  AND NOT EXISTS (
    SELECT 1 FROM orchestration_v2_projection_threads AS excluded_threads
    WHERE excluded_threads.thread_id = new.thread_id
      AND (
  excluded_threads.deleted_at IS NOT NULL
  OR excluded_threads.archived_at IS NOT NULL
  OR (
    json_valid(excluded_threads.payload_json) IS 1
    AND (
      json_extract(excluded_threads.payload_json, '$.lineage.relationshipToParent') IS 'subagent'
      OR json_extract(excluded_threads.payload_json, '$.lineage.sideChat') IS 1
      OR json_extract(excluded_threads.payload_json, '$.lineage.workflowStep') IS 1
      OR json_type(excluded_threads.payload_json, '$.delegatedFrom') IS 'object'
      OR json_extract(excluded_threads.payload_json, '$.handoff.state') IS 'departed'
    )
  )
)
  )

  AND 
  CASE
    WHEN NOT json_valid(new.payload_json) THEN NULL
    WHEN substr(json_extract(new.payload_json, '$.text'), 1, 11) = 'Ultrathink:' COLLATE NOCASE
      THEN ltrim(substr(json_extract(new.payload_json, '$.text'), 12), '	
                  　﻿')
    ELSE json_extract(new.payload_json, '$.text')
  END COLLATE BINARY <> '[User attached one or more files without additional text. Respond using the conversation context and the attached files.]'


      BEGIN
        INSERT INTO orchestration_v2_message_search (rowid, text)
        SELECT new.rowid, replace(replace(COALESCE(new.search_text, json_extract(new.payload_json, '$.text')), '’', ''''), '‘', '''')
        WHERE json_extract(new.payload_json, '$.text') IS NOT NULL;
      END;

CREATE TRIGGER orchestration_v2_message_search_update
      AFTER UPDATE ON orchestration_v2_projection_messages
      WHEN (old.streaming = 0 OR new.streaming = 0)
        AND (
          old.streaming IS NOT new.streaming
          OR old.role IS NOT new.role
          OR NOT (json_valid(old.payload_json) AND json_valid(new.payload_json))
          OR replace(replace(COALESCE(old.search_text, json_extract(old.payload_json, '$.text')), '’', ''''), '‘', '''') IS NOT replace(replace(COALESCE(new.search_text, json_extract(new.payload_json, '$.text')), '’', ''''), '‘', '''')
          OR json_extract(old.payload_json, '$.createdBy')
            IS NOT json_extract(new.payload_json, '$.createdBy')
        )
      BEGIN
        DELETE FROM orchestration_v2_message_search WHERE rowid = old.rowid AND old.streaming = 0;
        INSERT INTO orchestration_v2_message_search (rowid, text)
        SELECT new.rowid, replace(replace(COALESCE(new.search_text, json_extract(new.payload_json, '$.text')), '’', ''''), '‘', '''')
        WHERE 
  
  new.streaming = 0
  AND json_valid(new.payload_json)
  AND (
    new.role = 'assistant'
    OR (
      new.role = 'user'
      AND COALESCE(json_extract(new.payload_json, '$.createdBy'), 'user') = 'user'
    )
  )
  AND NOT EXISTS (
    SELECT 1 FROM orchestration_v2_projection_threads AS excluded_threads
    WHERE excluded_threads.thread_id = new.thread_id
      AND (
  excluded_threads.deleted_at IS NOT NULL
  OR excluded_threads.archived_at IS NOT NULL
  OR (
    json_valid(excluded_threads.payload_json) IS 1
    AND (
      json_extract(excluded_threads.payload_json, '$.lineage.relationshipToParent') IS 'subagent'
      OR json_extract(excluded_threads.payload_json, '$.lineage.sideChat') IS 1
      OR json_extract(excluded_threads.payload_json, '$.lineage.workflowStep') IS 1
      OR json_type(excluded_threads.payload_json, '$.delegatedFrom') IS 'object'
      OR json_extract(excluded_threads.payload_json, '$.handoff.state') IS 'departed'
    )
  )
)
  )

  AND 
  CASE
    WHEN NOT json_valid(new.payload_json) THEN NULL
    WHEN substr(json_extract(new.payload_json, '$.text'), 1, 11) = 'Ultrathink:' COLLATE NOCASE
      THEN ltrim(substr(json_extract(new.payload_json, '$.text'), 12), '	
                  　﻿')
    ELSE json_extract(new.payload_json, '$.text')
  END COLLATE BINARY <> '[User attached one or more files without additional text. Respond using the conversation context and the attached files.]'


          AND json_extract(new.payload_json, '$.text') IS NOT NULL;
      END;

CREATE TRIGGER orchestration_v2_message_search_delete
      AFTER DELETE ON orchestration_v2_projection_messages
      WHEN old.streaming = 0
      BEGIN
        DELETE FROM orchestration_v2_message_search WHERE rowid = old.rowid;
      END;

CREATE TRIGGER orchestration_v2_message_search_thread_exclude
      AFTER UPDATE ON orchestration_v2_projection_threads
      WHEN NOT (
  old.deleted_at IS NOT NULL
  OR old.archived_at IS NOT NULL
  OR (
    json_valid(old.payload_json) IS 1
    AND (
      json_extract(old.payload_json, '$.lineage.relationshipToParent') IS 'subagent'
      OR json_extract(old.payload_json, '$.lineage.sideChat') IS 1
      OR json_extract(old.payload_json, '$.lineage.workflowStep') IS 1
      OR json_type(old.payload_json, '$.delegatedFrom') IS 'object'
      OR json_extract(old.payload_json, '$.handoff.state') IS 'departed'
    )
  )
)
        AND (
  new.deleted_at IS NOT NULL
  OR new.archived_at IS NOT NULL
  OR (
    json_valid(new.payload_json) IS 1
    AND (
      json_extract(new.payload_json, '$.lineage.relationshipToParent') IS 'subagent'
      OR json_extract(new.payload_json, '$.lineage.sideChat') IS 1
      OR json_extract(new.payload_json, '$.lineage.workflowStep') IS 1
      OR json_type(new.payload_json, '$.delegatedFrom') IS 'object'
      OR json_extract(new.payload_json, '$.handoff.state') IS 'departed'
    )
  )
)
      BEGIN
        DELETE FROM orchestration_v2_message_search
        WHERE rowid IN (
          SELECT messages.rowid
          FROM orchestration_v2_projection_messages AS messages
          WHERE messages.thread_id = new.thread_id
            AND messages.streaming = 0
        );
      END;

CREATE TRIGGER orchestration_v2_message_search_thread_include
      AFTER UPDATE ON orchestration_v2_projection_threads
      WHEN (
  old.deleted_at IS NOT NULL
  OR old.archived_at IS NOT NULL
  OR (
    json_valid(old.payload_json) IS 1
    AND (
      json_extract(old.payload_json, '$.lineage.relationshipToParent') IS 'subagent'
      OR json_extract(old.payload_json, '$.lineage.sideChat') IS 1
      OR json_extract(old.payload_json, '$.lineage.workflowStep') IS 1
      OR json_type(old.payload_json, '$.delegatedFrom') IS 'object'
      OR json_extract(old.payload_json, '$.handoff.state') IS 'departed'
    )
  )
)
        AND NOT (
  new.deleted_at IS NOT NULL
  OR new.archived_at IS NOT NULL
  OR (
    json_valid(new.payload_json) IS 1
    AND (
      json_extract(new.payload_json, '$.lineage.relationshipToParent') IS 'subagent'
      OR json_extract(new.payload_json, '$.lineage.sideChat') IS 1
      OR json_extract(new.payload_json, '$.lineage.workflowStep') IS 1
      OR json_type(new.payload_json, '$.delegatedFrom') IS 'object'
      OR json_extract(new.payload_json, '$.handoff.state') IS 'departed'
    )
  )
)
      BEGIN
        DELETE FROM orchestration_v2_message_search
        WHERE rowid IN (
          SELECT messages.rowid
          FROM orchestration_v2_projection_messages AS messages
          WHERE messages.thread_id = new.thread_id
            AND messages.streaming = 0
        );
        INSERT INTO orchestration_v2_message_search (rowid, text)
        SELECT messages.rowid, replace(replace(COALESCE(messages.search_text, json_extract(messages.payload_json, '$.text')), '’', ''''), '‘', '''')
        FROM orchestration_v2_projection_messages AS messages
        WHERE messages.thread_id = new.thread_id
          AND 
  
  messages.streaming = 0
  AND json_valid(messages.payload_json)
  AND (
    messages.role = 'assistant'
    OR (
      messages.role = 'user'
      AND COALESCE(json_extract(messages.payload_json, '$.createdBy'), 'user') = 'user'
    )
  )
  AND NOT EXISTS (
    SELECT 1 FROM orchestration_v2_projection_threads AS excluded_threads
    WHERE excluded_threads.thread_id = messages.thread_id
      AND (
  excluded_threads.deleted_at IS NOT NULL
  OR excluded_threads.archived_at IS NOT NULL
  OR (
    json_valid(excluded_threads.payload_json) IS 1
    AND (
      json_extract(excluded_threads.payload_json, '$.lineage.relationshipToParent') IS 'subagent'
      OR json_extract(excluded_threads.payload_json, '$.lineage.sideChat') IS 1
      OR json_extract(excluded_threads.payload_json, '$.lineage.workflowStep') IS 1
      OR json_type(excluded_threads.payload_json, '$.delegatedFrom') IS 'object'
      OR json_extract(excluded_threads.payload_json, '$.handoff.state') IS 'departed'
    )
  )
)
  )

  AND 
  CASE
    WHEN NOT json_valid(messages.payload_json) THEN NULL
    WHEN substr(json_extract(messages.payload_json, '$.text'), 1, 11) = 'Ultrathink:' COLLATE NOCASE
      THEN ltrim(substr(json_extract(messages.payload_json, '$.text'), 12), '	
                  　﻿')
    ELSE json_extract(messages.payload_json, '$.text')
  END COLLATE BINARY <> '[User attached one or more files without additional text. Respond using the conversation context and the attached files.]'


          AND json_extract(messages.payload_json, '$.text') IS NOT NULL;
      END;
