package server

import "database/sql"

func shellThreadRows(tx *sql.Tx, predicate string, args ...any) ([]object, error) {
	threads, e := objects(tx, `SELECT json_set(t.payload_json,
 '$.latestRunId', r.run_id, '$.latestRunRequestedAt',r.requested_at,
 '$.latestRunStartedAt',json_extract(r.payload_json,'$.startedAt'), '$.latestRunCompletedAt',r.completed_at,
 '$.activeRunId',active.run_id,'$._activeStatus',active.status,
 '$.activityRunStatus',activity.status,'$.activityRunStartedAt',coalesce(json_extract(activity.payload_json,'$.workStartedAt'),json_extract(activity.payload_json,'$.startedAt'),activity.requested_at),
 '$.latestRunStopRequested',json(iif(EXISTS(SELECT 1 FROM orchestration_v2_projection_turn_items i WHERE i.thread_id=t.thread_id AND i.run_id=r.run_id AND i.type='run_interrupt_request'),'true','false')),
 '$.latestRunBackgroundWake',json(iif(EXISTS(SELECT 1 FROM orchestration_v2_projection_messages wake WHERE wake.message_id=json_extract(r.payload_json,'$.userMessageId')
 AND json_extract(wake.payload_json,'$.notification.source.kind') IN ('background_task','background_command','command','monitor')
 AND json_extract(wake.payload_json,'$.notification.source.work') IS NULL AND json_extract(wake.payload_json,'$.notification.outcome')='updated'
 AND json_extract(wake.payload_json,'$.delegatedCompletion') IS NULL)
 AND NOT EXISTS (SELECT 1 FROM orchestration_v2_projection_messages steer WHERE steer.run_id=r.run_id AND json_extract(steer.payload_json,'$.createdBy')='user'),'true','false')),
 '$.lastError',(`+latestProviderError+`),
 '$._terminalFailure',(SELECT i.payload_json FROM orchestration_v2_projection_turn_items i WHERE r.status='failed' AND i.thread_id=t.thread_id AND i.run_id=r.run_id AND i.type='error' AND i.status='failed' AND i.node_id IS json_extract(r.payload_json,'$.rootNodeId') ORDER BY i.updated_at DESC,i.ordinal DESC,i.turn_item_id DESC LIMIT 1),

 '$.status',coalesce(r.status,'idle'),
 '$._request',(SELECT payload_json FROM orchestration_v2_projection_runtime_requests
 WHERE thread_id=t.thread_id AND status='pending' ORDER BY kind='user_input',created_at DESC,runtime_request_id DESC LIMIT 1),
 '$._secret',(SELECT secret.payload_json FROM orchestration_v2_projection_runs live INDEXED BY orchestration_v2_projection_runs_thread_status_idx
 CROSS JOIN orchestration_v2_projection_turn_items secret INDEXED BY orchestration_v2_projection_turn_items_thread_run_idx
 WHERE live.thread_id=t.thread_id AND live.status IN ('preparing','starting','running','waiting') AND secret.thread_id=t.thread_id AND secret.run_id=live.run_id
 AND secret.type='secret_request' AND secret.status='waiting' ORDER BY secret.updated_at DESC,secret.turn_item_id DESC LIMIT 1),
 '$._link',(SELECT payload_json FROM orchestration_v2_projection_turn_items INDEXED BY orchestration_v2_projection_turn_items_waiting_link_idx
 WHERE thread_id=t.thread_id AND type='link_request' AND status='waiting' ORDER BY updated_at DESC,turn_item_id DESC LIMIT 1),
 '$.latestVisibleMessage',null,'$.latestUserMessageAt',(SELECT max(updated_at) FROM orchestration_v2_projection_messages m WHERE thread_id=t.thread_id AND role='user' AND NOT `+idleShellMessage+`),
 '$.latestUserAuthoredMessageAt',(SELECT max(updated_at) FROM orchestration_v2_projection_messages m WHERE thread_id=t.thread_id AND role='user' AND json_extract(m.payload_json,'$.createdBy')='user' AND NOT `+idleShellMessage+`),
 '$.pendingGuestMessageCount',(SELECT count(*) FROM json_each(t.payload_json,'$.guestShare.messages') WHERE json_extract(value,'$.status')='pending'),
 '$.hasActionableProposedPlan',json(iif(EXISTS(SELECT 1 FROM orchestration_v2_projection_plans WHERE thread_id=t.thread_id AND kind='proposed_plan' AND status='active'),'true','false')),
 '$.itemCount',coalesce((SELECT `+shellOwnCount+` FROM orchestration_v2_projection_thread_item_counts totals WHERE totals.thread_id=t.thread_id),0))
 FROM orchestration_v2_projection_threads t
 LEFT JOIN orchestration_v2_projection_runs r ON r.run_id=(`+presentedShellRun+`)
 LEFT JOIN orchestration_v2_projection_runs active ON active.run_id=(SELECT a.run_id FROM orchestration_v2_projection_runs a WHERE a.thread_id=t.thread_id AND a.status IN ('preparing','starting','running') AND NOT `+silentShellRun("a")+` ORDER BY a.ordinal DESC,a.run_id DESC LIMIT 1)
 LEFT JOIN orchestration_v2_projection_runs activity ON activity.run_id=(SELECT a.run_id FROM orchestration_v2_projection_runs a WHERE a.thread_id=t.thread_id AND a.status IN ('preparing','starting','running','waiting') AND NOT `+silentShellRun("a")+` ORDER BY a.ordinal DESC,a.run_id DESC LIMIT 1)
 WHERE t.deleted_at IS NULL AND `+predicate+` ORDER BY t.updated_at ASC,t.thread_id`, args...)
	if e != nil {
		return nil, e
	}
	work, e := loadShellWork(tx, threads)
	if e != nil {
		return nil, e
	}
	forks := make(map[string]*shellForkSource)
	for _, thread := range threads {
		thread["visibleItemCount"] = thread["itemCount"]
		if shellFork(thread) != nil {
			extra, err := shellInheritedCount(tx, thread, forks)
			if err != nil {
				return nil, err
			}
			thread["visibleItemCount"] = thread["itemCount"].(float64) + float64(extra)
		}
		if thread["group"] == nil {
			delete(thread, "group")
		}
		if tags := arrayField(thread, "tags"); len(tags) == 0 {
			delete(thread, "tags")
		}
		for _, k := range []string{"unsettledAt", "snoozedAt", "snoozedUntil", "pinnedAt", "autoSettleDisabledAt", "pinOrderKey", "opens", "titleRegeneration", "lastTitleRegeneration", "limitRecovery"} {
			if _, ok := thread[k]; !ok {
				thread[k] = nil
			}
		}
		if thread["pullRequests"] == nil {
			thread["pullRequests"] = []any{}
		}
		pending, err := shellPendingRequest(thread)
		if err != nil {
			return nil, err
		}
		if pending == nil {
			thread["pendingRuntimeRequest"] = nil
		} else {
			thread["pendingRuntimeRequest"] = pending
		}
		failureItem, err := shellStoredRecord(thread, "_terminalFailure", "OrchestrationV2TurnItemJson")
		if err != nil {
			return nil, err
		}
		failure := asObject(failureItem["failure"])
		if session := thread["lastError"]; session != nil && session != failure["message"] {
			failure = nil
		}
		if thread["lastError"] == nil {
			thread["lastError"] = failure["message"]
		}
		thread["lastErrorClass"], thread["lastErrorCode"] = failure["class"], failure["code"]
		thread["usageLimitResetAt"] = nil
		if failure["class"] == "usage_limit" {
			thread["usageLimitResetAt"] = failure["resetAt"]
		}
		work[rawString(thread, "id")].apply(thread)
		fields := storageContracts.Nodes[storageContracts.Roots["OrchestrationV2ThreadShell"]].Fields
		for key := range thread {
			if _, ok := fields[key]; !ok {
				delete(thread, key)
			}
		}
	}
	return threads, nil
}
