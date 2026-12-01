package server

import (
	"context"
	"database/sql"
)

type turnWorkspaceError struct {
	error
	signal, title string
}

func (t *turn) acquireRestoredWorkspace(ctx context.Context) (func(), error) {
	work := rawString(t.thread, "worktreePath")
	for {
		done, err := t.s.worktreeLeases.acquire(ctx, reservationPath(work))
		if err != nil {
			return nil, err
		}
		restored, err := t.s.restoreThreadWorkspace(ctx, t.thread, work)
		if err != nil {
			done()
			return nil, &turnWorkspaceError{err, "worktree-recreate-failure", "Couldn't recreate thread workspace"}
		}
		if pending, ok := t.s.recreatedWorktrees.LoadAndDelete(t.thread["id"]); ok && restored == nil {
			if previous := pending.(*restoredWorktree); previous.path == work {
				restored = previous
			}
		}
		if restored == nil {
			return done, nil
		}
		done()
		if err := t.s.runRestoredSetup(ctx, t.thread, restored); err != nil {
			return nil, &turnWorkspaceError{err, "worktree-setup-failure", "Couldn't set up restored workspace"}
		}
	}
}

func (t *turn) recordWorkspaceFailure(tx *sql.Tx, failure *turnWorkspaceError) error {
	id, ts := rawString(t.thread, "id"), now()
	run, node, attempt := t.run, t.prepared.node, t.prepared.attempt
	meta := changeMeta(run["id"], node["id"], run["providerInstanceId"], nil)
	item := object{
		"id":   "turn-item:run:" + launchIDPart(rawString(run, "id")) + ":signal:" + failure.signal,
		"type": "error", "threadId": id, "runId": run["id"], "nodeId": node["id"], "providerThreadId": run["providerThreadId"], "providerTurnId": nil, "nativeItemRef": nil, "parentItemId": nil,
		"title": failure.title, "startedAt": ts, "updatedAt": ts, "failure": object{"class": "provider_error", "message": failure.Error(), "code": nil, "retryable": nil},
	}
	for _, v := range []struct {
		kind string
		data object
	}{{"turn-item.updated", item}, {"run.updated", run}, {"run-attempt.updated", attempt}, {"node.updated", node}} {
		v.data["status"], v.data["completedAt"] = "failed", ts
		if err := storeSystemThreadChange(tx, id, threadChange{v.kind, ts, v.data, meta, nil}); err != nil {
			return err
		}
	}
	if t.startEffect != "" {
		_, err := tx.Exec("UPDATE orchestration_v2_effect_outbox SET status='succeeded',completed_at=?,updated_at=?,lease_owner=NULL WHERE effect_id=? AND status='running'", ts, ts, t.startEffect)
		return err
	}
	return nil
}
