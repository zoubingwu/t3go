package server

import (
	"database/sql"
	"errors"
	"slices"
)

func (c sidebarCommand) planArchive(tx *sql.Tx, root object, chats []object, stamp string) ([]threadLifecyclePlan, error) {
	if root["deletedAt"] != nil || root["archivedAt"] != nil {
		detail := "Thread " + c.thread + " is already archived."
		if root["deletedAt"] != nil {
			detail = "Thread " + c.thread + " is deleted."
		}
		return nil, c.failure(c.dispatchCause(detail), detail)
	}
	var plans []threadLifecyclePlan
	for i, t := range append([]object{root}, chats...) {
		owner := c
		if i > 0 {
			if t["archivedAt"] != nil {
				continue
			}
			owner = c.forSideChat(rawString(t, "id"))
		}
		p := object{}
		if err := loadCollections(tx, owner.thread, p, "subagents"); err != nil {
			return nil, owner.archiveTaskReadError(c, err)
		}
		if slices.ContainsFunc(p["subagents"].([]object), func(task object) bool {
			return task["origin"] == "app_owned" && task["childThreadId"] != nil && openWork(task)
		}) {
			if i > 0 {
				continue
			}
			detail := "Thread " + c.thread + " has running delegated tasks. Wait for them or cancel them before archiving."
			return nil, c.failure(c.dispatchCause(detail), detail)
		}
		plan, err := owner.archiveThread(tx, t, p, stamp)
		if err != nil {
			return nil, err
		}
		plans = append(plans, plan)
	}
	return plans, nil
}

func (c sidebarCommand) archiveTaskReadError(parent sidebarCommand, err error) error {
	var invalid *projectionSchemaError
	if !errors.As(err, &invalid) {
		return err
	}
	detail := invalid.detail()
	read := projectionSchemaCause(c.thread, detail, true)
	return parent.failure(parent.dispatchCause(read["cause"]), detail)
}

func (c sidebarCommand) archiveThread(tx *sql.Tx, t, p object, ts string) (threadLifecyclePlan, error) {
	plan := threadLifecyclePlan{threadChangeGroup: threadChangeGroup{command: c}}
	plan.attachments = pendingGuestAttachmentIDs(t)
	t["archivedAt"], t["updatedAt"], t["titleRegeneration"], t["guestShare"] = ts, ts, nil, nil
	endPullRequestWatches(t)
	work := threadSettlement{tx: tx, thread: t, changes: []threadChange{{"thread.archived", ts, t, changeMeta(nil, nil, t["providerInstanceId"], nil), t}}}
	sessions, err := work.read("OrchestrationV2ProviderSessionJson", boundSessionsSQL)
	if err != nil {
		return plan, c.providerReadError(err, true)
	}
	if err = loadCollections(tx, c.thread, p, "runs", "attempts", "nodes"); err != nil {
		return plan, c.archiveProjectionError(err)
	}
	runs := p["runs"].([]object)
	preparations, err := work.archivePreparations(runs)
	if err != nil {
		return plan, c.archiveProjectionError(err)
	}
	active := work.cancelLifecycleRuns(runs, ts, true)
	for _, item := range preparations {
		id := rawString(item, "runId")
		item["status"], item["title"], item["completedAt"], item["updatedAt"] = "cancelled", "Workspace preparation cancelled", ts, ts
		work.add("turn-item.updated", ts, item, changeMeta(id, item["nodeId"], active[id]["providerInstanceId"], nil))
	}
	work.cancelLifecycleExecution(p, active, ts)
	work.disposeAllCompletions(runs, p["subagents"].([]object), ts)
	if err = work.closePendingLinks(ts); err != nil {
		return plan, c.archiveTaskReadError(c, err)
	}
	for _, session := range sessions {
		if liveSession(session) {
			work.changes = append(work.changes, detachSession(session, "Thread archived.", ts))
		}
	}
	plan.changes = work.changes
	return plan, nil
}

func pendingGuestAttachmentIDs(t object) []string {
	var ids []string
	for _, v := range arrayField(asObject(t["guestShare"]), "messages") {
		msg := asObject(v)
		if msg["status"] == "pending" {
			for _, file := range arrayField(msg, "attachments") {
				ids = append(ids, rawString(asObject(file), "id"))
			}
		}
	}
	return ids
}

func (c sidebarCommand) archiveProjectionError(err error) error {
	var invalid *projectionSchemaError
	if errors.As(err, &invalid) {
		return c.schemaFailure(invalid, true)
	}
	return err
}

func (s *threadSettlement) archivePreparations(runs []object) ([]object, error) {
	var preparing []string
	for _, r := range runs {
		if r["status"] == "preparing" {
			preparing = append(preparing, rawString(r, "id"))
		}
	}
	if len(preparing) == 0 {
		return nil, nil
	}
	items, err := s.read("OrchestrationV2TurnItemJson", `SELECT payload_json FROM orchestration_v2_projection_turn_items
	WHERE thread_id=? AND type='command_execution' AND run_id IN (SELECT value FROM json_each(?)) ORDER BY ordinal,turn_item_id`, jsonValue(preparing))
	if err != nil {
		return nil, err
	}
	first := map[string]object{}
	for _, item := range items {
		id := rawString(item, "runId")
		if first[id] == nil && item["input"] == "Preparing workspace" && item["status"] == "running" {
			first[id] = item
		}
	}
	var pending []object
	for _, id := range preparing {
		if item := first[id]; item != nil {
			pending = append(pending, item)
		}
	}
	return pending, nil
}

func (p threadLifecyclePlan) enqueueArchive(tx *sql.Tx, ts string) error {
	if len(p.attachments) > 0 {
		req := object{"type": "attachment.cleanup", "attachmentIds": p.attachments}
		if err := insertLocalEffect(tx, p.command, "attachment.cleanup", req, "effect:"+p.command.id+":guest-attachment.cleanup", ts); err != nil {
			return err
		}
	}
	for _, v := range p.changes {
		if v.kind == "provider-session.detached" {
			if err := enqueueSessionDetach(tx, p.command, v.payload); err != nil {
				return err
			}
		}
	}
	return enqueueLocalEffect(tx, p.command, "terminal.cleanup", object{"type": "terminal.cleanup"}, "", ts)
}
