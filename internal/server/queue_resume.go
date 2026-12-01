package server

import (
	"database/sql"
	"slices"
)

// User submissions can release a queue held by a previous server process.
func isQueueReleaseInput(input object) bool {
	return input["createdBy"] == "user" && (input["creationSource"] == "web" || input["creationSource"] == "mobile") && input["scheduledTaskId"] == nil && input["steerFollowUpOfRunId"] == nil
}

func releaseQueuedRun(run object, ts string) threadChange {
	run["queueHeld"] = false
	return threadChange{"run.updated", ts, run, changeMeta(run["id"], nil, run["providerInstanceId"], nil), nil}
}

func followsThreadModel(msg object) bool {
	return msg["followsThreadSelection"] == true || msg["delegatedCompletion"] != nil || (asObject(asObject(msg["notification"])["source"])["kind"] == "monitor" && !(msg["createdBy"] == "agent" && msg["creationSource"] == "provider"))
}

func queuedModel(thread, run, msg object) object {
	if run == nil || followsThreadModel(msg) {
		return asObject(thread["modelSelection"])
	}
	return asObject(run["modelSelection"])
}

func (c sidebarCommand) resumeQueue(tx *sql.Tx, thread, input object, ts string) ([]threadChange, string, error) {
	if thread["archivedAt"] != nil || thread["deletedAt"] != nil {
		return nil, "Thread " + c.thread + " is not active.", nil
	}
	runs, msgs, err := queueInputs(tx, c.thread)
	if err != nil {
		return nil, "", err
	}
	_, queue := latestAndQueuedRuns(runs)
	var next object
	if selected := input["runId"]; selected != nil {
		next = recordWithField(queue, "id", selected)
		message := msgs[rawString(next, "userMessageId")]
		busy := slices.ContainsFunc(runs, func(r object) bool { return activeRun(r) && r["status"] != "queued" })
		if next == nil || message == nil || message["notification"] != nil || message["delegatedCompletion"] != nil || busy {
			return nil, "A queued user message can only be sent now while the thread is stopped.", nil
		}
	} else if len(queue) > 0 {
		next = queueDeliveryOrder(slices.Clone(queue), msgs)[0]
	}
	model := queuedModel(thread, next, msgs[rawString(next, "userMessageId")])
	_, limited, err := queueFailure(tx, c.thread, runs, rawString(model, "instanceId"), ts, true)
	if err != nil {
		return nil, "", err
	}
	if limited {
		return nil, "Continue the limited thread before resuming its queue.", nil
	}
	if slices.ContainsFunc(runs, func(r object) bool { return pendingWorkspace(thread, r) }) {
		return nil, "Retry worktree setup or choose a workspace before resuming the queue.", nil
	}
	if len(queue) == 0 {
		return []threadChange{{"thread.metadata-updated", ts, thread, object{}, thread}}, "", nil
	}
	changes := make([]threadChange, 0, len(queue))
	for _, run := range queue {
		changes = append(changes, releaseQueuedRun(run, ts))
	}
	return changes, "", nil
}

// Automatic delivery also waits for a future reset on a different provider's last failed run.
func queueFailure(tx *sql.Tx, id string, runs []object, instance, ts string, user bool) (object, bool, error) {
	var matching []object
	for _, r := range runs {
		if r["providerInstanceId"] == instance {
			matching = append(matching, r)
		}
	}
	last, _ := latestAndQueuedRuns(matching)
	if last["status"] != "failed" {
		return nil, false, nil
	}
	failure, err := rootQueueFailure(tx, id, last)
	if err != nil || failure["class"] != "usage_limit" {
		return failure, false, err
	}
	matches, err := queueSessionMatches(tx, id, instance, failure)
	if err != nil || !matches {
		return failure, false, err
	}
	latest, _ := latestAndQueuedRuns(runs)
	reset, _ := legacyTime(rawString(failure, "resetAt"))
	current, _ := legacyTime(ts)
	return failure, latest["id"] == last["id"] || !user && reset > current, nil
}
