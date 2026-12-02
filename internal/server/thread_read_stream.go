package server

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"time"
)

const sidebarEventList = "('thread.archived','thread.unarchived','thread.visit-recorded','thread.marked-unread','thread.tags-updated','thread.issue-synced','thread.pinned','thread.unpinned','thread.pin-reordered','thread.active-reordered','thread.snoozed','thread.unsnoozed','thread.settled','thread.unsettled','thread.auto-settle-set','thread.interaction-mode-updated','thread.runtime-mode-updated','thread.model-selection-updated','thread.provider-switched')"

// Settlement and process recovery can update several records under one command receipt.
// A queued send has a run.created event but no provider start in its command batch.
const queuedSendEvents = `EXISTS (SELECT 1 FROM orchestration_events batch WHERE batch.command_id=events.command_id
 AND ((batch.event_type='run.created' AND json_extract(batch.payload_json,'$.status')='queued')
 OR (batch.event_type='turn-item.updated' AND json_extract(batch.payload_json,'$.inputIntent')='steer')))`

// A bounded snapshot can omit every rolled-back run. Deliver the committed
// suffix as events so connected clients can observe the run before it disappears.
const rewindBatch = `(command_id IS NULL AND (
 (event_type IN ('node.updated','run.updated') AND json_extract(payload_json,'$.status')='rolled_back') OR
 (event_type='checkpoint.captured' AND json_extract(payload_json,'$.status')='stale') OR
 (event_type IN ('provider-thread.updated','thread.metadata-updated') AND EXISTS (SELECT 1 FROM orchestration_events r
 WHERE r.stream_id=events.stream_id AND r.occurred_at=events.occurred_at AND r.command_id IS NULL AND r.event_type='run.updated' AND json_extract(r.payload_json,'$.status')='rolled_back'))))`

const sidebarReplayable = `(event_type IN ` + sidebarEventList + ` OR ` + rewindBatch + ` OR EXISTS (SELECT 1 FROM orchestration_command_receipts r WHERE r.command_id=events.command_id AND r.command_type='thread.metadata.update') OR (` + queuedSendEvents + `) OR (event_type IN ('thread.deleted','checkpoint.rollback-requested','thread.pull-request-synced','thread.pull-request-link-updated','provider-thread.updated','thread.metadata-updated','run.updated','turn-item.updated','node.updated','runtime-request.updated','run-attempt.updated','subagent.updated','thread.guest-share-updated','provider-session.detached','provider-session.updated','run.background-work-cancelled','message.updated','provider-turn.updated') AND EXISTS (SELECT 1 FROM orchestration_command_receipts receipt WHERE receipt.command_id=events.command_id AND receipt.command_type IN ('thread.delete','thread.archive','thread.guest-message.dismiss','thread.guest-share.close','thread.guest-share.open','thread.guest-share.redeem','thread.guest-message.submit','delegated_task.completion-delivery.acknowledge','delegated_task.completion-delivery.dispose','notification.delivery.accept','checkpoint.rollback','checkpoint.rollback.fail','thread.pull-request.link','thread.pull-request.unlink','thread.pull-request-link.sync','thread.pull-request.sync','thread.settle','thread.auto-settle','provider-runtime.reconcile','queued-message.promote-to-steer','queued-run.reorder','queued-run.edit','queued-run.cancel','queued-run.start','queue.resume','prepared-run.retry','prepared-run.progress','prepared-run.fail','prepared-run.release','thread.stop','subagent.stop','thread.runtime-mode.set','thread.model-selection.set','provider.switch','provider-session.detach','run.interrupt','thread.interrupt.unresponsive','thread.background-work.settle'))))`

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
	// Inspect sizes and types first. Messages and other large events use the normal snapshot path.
	var count, others, size int
	err = tx.QueryRow("SELECT COUNT(*),COALESCE(SUM(NOT "+sidebarReplayable+"),0),COALESCE(SUM(CASE WHEN "+sidebarReplayable+" THEN length(CAST(payload_json AS BLOB)) ELSE 0 END),0) FROM (SELECT stream_id,occurred_at,command_id,event_type,"+restoredEventPayload+" AS payload_json FROM orchestration_events WHERE "+filter+" AND sequence>? ORDER BY sequence LIMIT 129) AS events", args...).Scan(&count, &others, &size)
	if err != nil || count > 128 || others != 0 || size > 1<<20 {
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
		if kind == "provider-thread.updated" {
			payload = providerThreadDefaults(payload)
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
