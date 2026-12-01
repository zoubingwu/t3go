package server

import (
	"database/sql"
	"fmt"
)

const sharedRestoreMessage = "File restore requires an isolated worktree. This workspace may contain changes from another thread or a side chat. Rewind the conversation without restoring files instead, or delete side chats you no longer need."
const failedRollbackMessage = "The provider could not roll back this conversation. Try again; if it keeps failing, check the provider and server logs."

type rollbackCommand struct {
	effect object
}

func rollbackRow(tx *sql.Tx, schema, query string, args ...any) (object, error) {
	rows, err := storedObjects(tx, schema, query, args...)
	if len(rows) == 0 || err != nil {
		return nil, err
	}
	return rows[0], nil
}

type rewindPoint struct {
	provider, scope, checkpoint, turn, task object
	ordinal                                 int
}

func readRewindPoint(tx *sql.Tx, t, req object) (rewindPoint, string, error) {
	var p rewindPoint
	var err error
	tid, id := t["id"], rawString(req, "checkpointId")
	p.provider, err = rollbackRow(tx, "OrchestrationV2ProviderThreadJson", "SELECT payload_json FROM orchestration_v2_projection_provider_threads WHERE provider_thread_id=?2 AND "+taskProviderFilter, tid, t["activeProviderThreadId"])
	if err != nil {
		return p, "", err
	}
	if p.provider == nil {
		return p, "No active provider thread exists for rollback.", nil
	}
	if p.provider["providerSessionId"] == nil {
		return p, "Provider thread " + rawString(p.provider, "id") + " has no provider session.", nil
	}
	p.checkpoint, err = rollbackRow(tx, "OrchestrationV2CheckpointJson", "SELECT payload_json FROM orchestration_v2_projection_checkpoints WHERE thread_id=? AND checkpoint_id=?", tid, id)
	if err != nil {
		return p, "", err
	}
	if p.checkpoint == nil {
		return p, "Checkpoint " + id + " was not found.", nil
	}
	status := rawString(p.checkpoint, "status")
	var repoRestore bool
	if req["restoreFiles"] != false && t["worktreePath"] != nil {
		task, err := lookupTaskFolder(tx, rawString(t, "worktreePath"))
		if err != nil {
			return p, "", err
		}
		p.task = asObject(task["taskFolder"])
		if status == "missing" && p.task != nil && p.task["projectIsWorktree"] == false {
			records, err := storedObjects(tx, "OrchestrationV2CheckpointJson", `SELECT c.payload_json FROM orchestration_v2_projection_checkpoints c JOIN orchestration_v2_projection_checkpoint_scopes s USING(scope_id,thread_id) WHERE c.thread_id=? AND json_type(s.payload_json,'$.repositoryPath')='text' ORDER BY ordinal_within_scope`, tid)
			if err != nil {
				return p, "", err
			}
			for _, rows := range groupRecords(records, "scopeId") {
				if repositoryRewindTarget(rows, int(queueNumber(p.checkpoint, "appRunOrdinal"))) != nil {
					repoRestore = true
					break
				}
			}
		}
	}
	if status != "ready" && !(req["restoreFiles"] == false && (status == "missing" || status == "error")) && !repoRestore {
		return p, fmt.Sprintf("Checkpoint %s is %s and cannot be restored.", id, status), nil
	}
	sid := rawString(p.checkpoint, "scopeId")
	p.scope, err = rollbackRow(tx, "OrchestrationV2CheckpointScopeJson", "SELECT payload_json FROM orchestration_v2_projection_checkpoint_scopes WHERE thread_id=? AND scope_id=?", tid, sid)
	if err != nil {
		return p, "", err
	}
	if p.scope == nil {
		return p, "Checkpoint scope " + sid + " was not found.", nil
	}
	if sid != req["scopeId"] {
		return p, fmt.Sprintf("Checkpoint %s belongs to scope %s, not %s.", id, sid, req["scopeId"]), nil
	}
	if _, ok := p.scope["repositoryPath"].(string); ok {
		return p, "Checkpoint " + id + " belongs to a tracked repository; roll back to the thread's own checkpoint instead.", nil
	}
	if req["restoreFiles"] != false {
		safe, err := isolatedRestore(tx, t, p.scope, p.task)
		if err != nil {
			return p, "", err
		}
		if !safe {
			return p, sharedRestoreMessage, nil
		}
	}
	p.ordinal = int(queueNumber(p.checkpoint, "appRunOrdinal"))
	if p.ordinal > 0 {
		p.turn, err = rollbackRow(tx, "OrchestrationV2ProviderTurnJson", `WITH target AS (SELECT json_extract(payload_json,'$.activeAttemptId') AS attempt FROM orchestration_v2_projection_runs WHERE thread_id=?1 AND ordinal=?2 AND status!='rolled_back')
 SELECT p.payload_json FROM orchestration_v2_projection_provider_turns p,target WHERE p.thread_id=?1 AND (p.run_attempt_id=target.attempt OR p.provider_turn_id=(SELECT provider_turn_id FROM orchestration_v2_projection_run_attempts WHERE thread_id=?1 AND attempt_id=target.attempt)) ORDER BY (p.run_attempt_id IS target.attempt) DESC,p.ordinal DESC LIMIT 1`, tid, p.ordinal)
		if err != nil {
			return p, "", err
		}
		if p.turn == nil {
			return p, "Cannot roll back to checkpoint " + id + ": its provider turn is unavailable.", nil
		}
		if p.turn["providerThreadId"] != p.provider["id"] {
			return p, fmt.Sprintf("Cannot roll back provider thread %s to checkpoint %s: target provider turn %s belongs to provider thread %s.", p.provider["id"], id, p.turn["id"], p.turn["providerThreadId"]), nil
		}
	}
	return p, "", nil
}

func (c sidebarCommand) requestRollback(tx *sql.Tx, t, input object, ts string) ([]threadChange, string, error) {
	point, detail, err := readRewindPoint(tx, t, input)
	if detail != "" || err != nil {
		return nil, detail, err
	}

	req := object{"type": "provider-thread.rollback", "providerThreadId": point.provider["id"], "scopeId": point.scope["id"], "checkpointId": point.checkpoint["id"]}
	if restore, ok := input["restoreFiles"]; ok && restore != nil {
		req["restoreFiles"] = restore
	}
	c.rollback.effect = req
	t["rollbackRequestId"], t["rollbackFailure"], t["rollbackUnrestored"], t["updatedAt"] = c.id, nil, nil, ts
	return []threadChange{{"thread.metadata-updated", ts, t, changeMeta(nil, nil, t["providerInstanceId"], nil), t}, {"checkpoint.rollback-requested", ts, object{"scopeId": req["scopeId"], "checkpointId": req["checkpointId"], "requestedAt": ts}, changeMeta(nil, nil, asObject(t["modelSelection"])["instanceId"], nil), nil}}, "", nil
}
