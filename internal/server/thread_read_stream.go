package server

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"time"
)

func threadSnapshotCause(id string, err error) object {
	cause := threadReadFailureCause(id, err)
	var invalid *projectionSchemaError
	if errors.As(err, &invalid) && invalid.schema != "OrchestrationV2AppThreadJson" {
		read := asObject(cause["cause"])
		cause["cause"] = namedCause("ProjectionStoreReadError", rawString(read, "message"), read)
	}
	return cause
}

func threadSnapshotError(id string, err error) error {
	return &rpcFailure{object{"_tag": "OrchestrationV2GetThreadProjectionError", "threadId": id, "message": "Failed to load orchestration V2 thread " + id, "cause": threadSnapshotCause(id, err)}}
}

// Read the log and shell rows from one snapshot so a concurrent visit is
// included here or picked up by the next notification.
func (s *Server) threadDelta(id string, cursor int64, resume bool) ([]object, int64, bool, error) {
	tx, err := s.exportReaders.BeginTx(s.ctx, nil)
	if err != nil {
		return nil, cursor, false, err
	}
	defer tx.Rollback()
	filter := "aggregate_kind='thread' AND application_event_version=2 AND stream_id=?"
	args := []any{id}
	var head, pruned int64
	err = tx.QueryRow("SELECT COALESCE(MAX(sequence),0),(SELECT COALESCE(MAX(last_sequence),0) FROM orchestration_v2_projection_metadata WHERE projection_name='event-log-pruned-through') FROM orchestration_events WHERE "+filter, args...).Scan(&head, &pruned)
	if err != nil || cursor > head || cursor < head && cursor < pruned {
		return nil, cursor, false, err
	}
	if head == cursor {
		return nil, cursor, true, nil
	}
	args = append(args, cursor)
	// Bound the replay before loading bodies. Live provider events share the
	// thread log with commands and need no corresponding command receipt.
	var count, size int64
	err = tx.QueryRow("SELECT COUNT(*),COALESCE(SUM(size),0) FROM (SELECT octet_length("+restoredEventPayload+") AS size FROM orchestration_events WHERE "+filter+" AND sequence>? ORDER BY sequence LIMIT 129)", args...).Scan(&count, &size)
	if err != nil || count > 128 || size > 1<<20 {
		return nil, cursor, false, err
	}
	values, err := storedThreadEvents(tx, id, cursor, resume)
	if err != nil {
		return nil, cursor, false, err
	}
	if resume && len(jsonValue(values)) > 1<<20 {
		return nil, cursor, false, nil
	}
	return values, head, true, tx.Commit()
}

func storedThreadEvents(tx *sql.Tx, id string, cursor int64, resume bool) ([]object, error) {
	const eventColumns = `sequence,stream_id,event_id,event_type,occurred_at,metadata_json,
 CASE WHEN event_type='turn-item.updated' AND json_extract(payload_json,'$.title')='Workspace preparation cancelled'
 THEN EXISTS(SELECT 1 FROM orchestration_command_receipts r WHERE r.command_id=orchestration_events.command_id AND r.command_type='thread.archive')
 ELSE 0 END,`
	rows, err := tx.Query("SELECT "+eventColumns+restoredEventPayload+" FROM orchestration_events WHERE aggregate_kind='thread' AND application_event_version=2 AND stream_id=? AND sequence>? ORDER BY sequence LIMIT 128", id, cursor)
	if err != nil {
		return nil, err
	}
	var values []object
	for rows.Next() {
		var id, thread, kind, ts string
		var seq int64
		var meta, raw []byte
		var archivedPreparation bool
		if err = rows.Scan(&seq, &thread, &id, &kind, &ts, &meta, &archivedPreparation, &raw); err != nil {
			break
		}
		var info, payload object
		if err = json.Unmarshal(meta, &info); err != nil {
			break
		}
		if err = json.Unmarshal(raw, &payload); err != nil {
			break
		}
		switch kind {
		case "provider-thread.updated":
			payload = providerThreadDefaults(payload)
		case "turn-item.updated":
			payload = wireItem(payload)
		case "checkpoint.captured":
			payload = capCheckpoint(payload)
		case "context-handoff.updated":
			wireHandoff(payload)
		}
		if kind == "thread.settled" && !resume {
			for _, field := range []string{"pullRequests", "limitRecovery"} {
				if _, ok := payload[field]; !ok {
					payload[field] = nil
				}
			}
		}
		// The live Effect encoder includes explicit undefined fields as null.
		// The persisted event omits them when clients replay the same sequence.
		if !resume && kind == "thread.archived" && payload["pullRequests"] == nil {
			payload["pullRequests"] = nil
		}
		if !resume && archivedPreparation && payload["type"] == "command_execution" && payload["nodeId"] == nil {
			info["nodeId"] = nil
		}
		event := object{"id": id, "type": kind, "threadId": thread, "occurredAt": ts, "payload": payload}
		for k, v := range info {
			event[k] = v
		}
		values = append(values, object{"kind": "event", "sequence": seq, "event": event})
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return nil, err
	}
	return values, nil
}

func readShellChange(tx *sql.Tx, id string, seq int64) (object, error) {
	threads, err := shellThreadRows(tx, "t.thread_id=?", id)
	if err != nil {
		return nil, err
	}
	if len(threads) == 0 || threads[0]["archivedAt"] != nil {
		return object{"kind": "thread.removed", "location": "active", "sequence": seq, "threadId": id}, nil
	}
	return object{"kind": "thread.updated", "location": "active", "sequence": seq, "thread": threads[0]}, nil
}

type sentShell struct {
	digest [sha256.Size]byte
	at     time.Time
}

// Repeated opens within ten minutes can produce real events with identical
// shells. Keep the thread log intact while suppressing redundant sidebar updates.
func (sent shellHistory) filter(values []object) []object {
	out := values[:0]
	for _, v := range values {
		switch v["kind"] {
		case "snapshot":
			if v["resolvedRepositoryIdentityRoots"] == nil {
				clear(sent)
			}
		case "thread.removed":
			delete(sent, rawString(v, "threadId"))
		case "thread.updated":
			row := maps.Clone(asObject(v["thread"]))
			id := rawString(row, "id")
			delete(row, "updatedAt")
			digest := sha256.Sum256([]byte(jsonValue(row)))
			prev, ok := sent[id]
			if ok && prev.digest == digest && time.Since(prev.at) < 5*time.Second {
				continue
			}
			sent[id] = sentShell{digest, time.Now()}
		}
		out = append(out, v)
	}
	return out
}

type shellHistory map[string]sentShell
