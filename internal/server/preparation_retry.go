package server

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
)

const retryPreparation = "prepared-run.retry"

type preparationRetry struct {
	thread, run, msg, provider object
	execution                  *preparedRun
}

func (r *preparationRetry) plan(tx *sql.Tx, thread object, id, ts string) ([]threadChange, string, error) {
	tid := rawString(thread, "id")
	runs, err := storedObjects(tx, "OrchestrationV2RunJson", "SELECT payload_json FROM orchestration_v2_projection_runs WHERE thread_id=? ORDER BY ordinal", tid)
	if err != nil {
		return nil, "", err
	}
	run := recordWithField(runs, "id", id)
	unavailable := "Run " + id + " has no failed workspace preparation to retry."
	if run["status"] != "failed" || run["workspacePreparation"] == nil || thread["archivedAt"] != nil || thread["deletedAt"] != nil {
		return nil, unavailable, nil
	}
	execution, provider, err := queuedExecution(tx, tid, run)
	if err != nil {
		return nil, "", err
	}
	items, err := storedObjects(tx, "OrchestrationV2TurnItemJson", "SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND run_id=? AND type IN ('command_execution','error') ORDER BY ordinal,turn_item_id", tid, id)
	if err != nil {
		return nil, "", err
	}
	var failure object
	for _, item := range items {
		if item["type"] == "command_execution" && item["input"] == "Preparing workspace" && execution.item == nil {
			execution.item = item
		}
		if item["type"] == "error" && item["status"] == "failed" && asObject(item["failure"])["code"] == "workspace_preparation_failed" && failure == nil {
			failure = item
		}
	}
	if provider == nil || execution.node == nil || execution.attempt == nil || execution.item == nil || failure == nil {
		return nil, unavailable, nil
	}
	for _, other := range runs {
		if other["status"] != "queued" && activeRun(other) {
			return nil, "Another run is active on this thread.", nil
		}
	}
	messages, err := storedObjects(tx, "OrchestrationV2ConversationMessageJson", "SELECT payload_json FROM orchestration_v2_projection_messages WHERE thread_id=? AND message_id=?", tid, run["userMessageId"])
	if err != nil {
		return nil, "", err
	}
	if len(messages) > 0 {
		r.msg = messages[0]
	}
	r.thread, r.run, r.provider, r.execution = thread, run, provider, execution
	latest, queued := latestAndQueuedRuns(runs)
	failure["status"], failure["updatedAt"] = "cancelled", ts
	item := execution.item
	for _, key := range []string{"output", "exitCode", "outputIndicatesFailure"} {
		delete(item, key)
	}
	item["status"], item["title"], item["updatedAt"], item["completedAt"] = "running", "Preparing workspace", ts, nil
	execution.attempt["status"], execution.attempt["completedAt"] = "pending", nil
	execution.node["status"], execution.node["completedAt"] = "pending", nil
	run["status"], run["completedAt"] = "preparing", nil
	meta := changeMeta(id, run["rootNodeId"], run["providerInstanceId"], nil)
	changes := []threadChange{
		{"turn-item.updated", ts, failure, meta, nil},
		{"turn-item.updated", ts, item, meta, nil},
		{"run-attempt.updated", ts, execution.attempt, meta, nil},
		{"node.updated", ts, execution.node, meta, nil},
		{"run.updated", ts, run, meta, nil},
	}
	if latest["id"] == id {
		for _, q := range queued {
			if q["queueHeld"] == true {
				changes = append(changes, releaseQueuedRun(q, ts))
			}
		}
	}
	return changes, "", nil
}

func (r *preparationRetry) start(s *Server, c sidebarCommand) {
	w := launchWorkspace{s: s, project: rawString(r.thread, "projectId"), thread: c.thread, command: c.id, strategy: asObject(r.run["workspacePreparation"])}
	t := s.restoreTurn(r.thread, r.run, r.provider, r.msg, r.execution, "")
	if err := s.db.QueryRow("SELECT workspace_root,title FROM projection_projects WHERE project_id=? AND deleted_at IS NULL", w.project).Scan(&w.root, &w.title); err != nil {
		t.id = rawString(r.run, "id")
		if errors.Is(err, sql.ErrNoRows) {
			err = errors.New("Project no longer exists.")
		}
		if failErr := t.recordPreparation(c.id, "failed", fmt.Errorf("Workspace preparation failed during resolve project: %w", err)); failErr != nil {
			fmt.Fprintln(os.Stderr, "Persist workspace preparation failure:", failErr)
		}
		return
	}
	if w.strategy["type"] == "worktree" && r.thread["worktreePath"] != nil && r.thread["branch"] != nil {
		w.reuseBase = rawString(w.strategy, "baseRef")
		w.strategy = object{"type": "existing_worktree", "worktreePath": r.thread["worktreePath"], "branch": r.thread["branch"]}
	}
	if r.msg["createdBy"] == "agent" || r.msg["createdBy"] == nil && r.thread["createdBy"] == "agent" {
		w.asker = rawString(r.msg, "senderThreadId")
		if w.asker == "" {
			w.asker = c.thread
		}
	}
	s.startTurn(t, rawString(r.msg, "text"), &w)
}
