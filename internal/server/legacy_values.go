package server

import (
	"database/sql"
	"strings"
	"time"
)

func rawString(m object, k string) string { s, _ := m[k].(string); return s }
func legacyDate(value any, fallback string) string {
	s, _ := value.(string)
	if ms, ok := legacyTime(s); ok {
		return iso(time.UnixMilli(ms))
	}
	return fallback
}
func legacyDates(r object, at string) (string, string) {
	created := legacyDate(r["created_at"], legacyDate(r["updated_at"], at))
	return created, legacyDate(r["updated_at"], created)
}
func addLegacyLink(links []any, single any) []any {
	if links == nil {
		links = []any{}
	}
	m, ok := single.(object)
	if !ok {
		return links
	}
	pr := legacyPull{rawString(m, "repository"), rawString(m, "url"), m["number"].(float64)}
	host, repo := pr.key()
	for _, l := range links {
		link := l.(object)
		if link["number"] != pr.number {
			continue
		}
		if strings.EqualFold(rawString(link, "host"), host) && strings.EqualFold(canonicalLegacyRepo(rawString(link, "repository")), repo) {
			return links
		}
	}
	return append(links, object{"host": host, "repository": repo, "number": pr.number, "url": pr.url, "source": "manual", "linkedAt": "1970-01-01T00:00:00.000Z", "snapshot": nil, "stack": nil})
}

func legacyThread(r object, at string) object {
	created, updated := legacyDates(r, at)
	model, _ := legacyDecode("ModelSelection", rawString(r, "model_selection_json")).(object)
	if model == nil {
		model = object{"instanceId": "codex", "model": "gpt-6-astra"}
	}
	id := rawString(r, "thread_id")
	title := strings.Trim(rawString(r, "title"), jsWhitespace)
	if title == "" {
		title = "Untitled thread"
	}
	mode := rawString(r, "runtime_mode")
	switch mode {
	case "approval-required", "auto-accept-edits", "auto":
	default:
		mode = "full-access"
	}
	interaction := "default"
	if r["interaction_mode"] == "plan" {
		interaction = "plan"
	}
	single := legacyDecode("ThreadLinkedPullRequest", rawString(r, "linked_pull_request_json"))
	t := object{"id": id, "projectId": r["project_id"], "createdBy": "system", "creationSource": "server", "title": title,
		"providerInstanceId": model["instanceId"], "modelSelection": model, "runtimeMode": mode, "interactionMode": interaction,
		"linkedPullRequest": single, "pullRequests": addLegacyLink(legacyArray("ThreadPullRequestLink", rawString(r, "pull_requests_json")), single),
		"branchPullRequest":      legacyDecode("ThreadLinkedPullRequest", rawString(r, "branch_pull_request_json")),
		"activeProviderThreadId": nil, "historyOrigin": "v1_import", "lineage": object{"parentThreadId": nil, "relationshipToParent": nil, "rootThreadId": id},
		"forkedFrom": nil, "createdAt": created, "updatedAt": updated, "lastVisitedAt": nil, "settledOverride": nil}
	if v := r["settled_override"]; v == "active" || v == "settled" {
		t["settledOverride"] = v
	}
	for k, col := range map[string]string{"branch": "branch", "worktreePath": "worktree_path", "activeOrderKey": "active_order_key", "pinOrderKey": "pin_order_key"} {
		t[k] = nil
		if s := strings.Trim(rawString(r, col), jsWhitespace); s != "" {
			t[k] = s
		}
	}
	for k, col := range map[string]string{"archivedAt": "archived_at", "settledAt": "settled_at", "unsettledAt": "unsettled_at", "snoozedUntil": "snoozed_until", "snoozedAt": "snoozed_at", "pinnedAt": "pinned_at", "autoSettleDisabledAt": "auto_settle_disabled_at", "deletedAt": "deleted_at"} {
		t[k] = nil
		if r[col] != nil {
			t[k] = legacyDate(r[col], updated)
		}
	}
	return t
}

func writeLegacyMessage(tx *sql.Tx, r object, at string) error {
	created, updated := legacyDates(r, at)
	id, thread, role := rawString(r, "message_id"), rawString(r, "thread_id"), rawString(r, "role")
	text := rawString(r, "text")
	attachments := legacyArray("ChatAttachment", rawString(r, "attachments_json"))
	actor := "agent"
	if role == "user" {
		actor = "user"
	}
	m := object{"createdBy": actor, "creationSource": "server", "id": id, "threadId": thread, "runId": nil, "nodeId": nil, "role": role, "text": text, "attachments": attachments, "streaming": false, "createdAt": created, "updatedAt": updated}
	itemID := "migration:v1:turn-item:" + id
	item := object{"id": itemID, "threadId": thread, "runId": nil, "nodeId": nil, "providerThreadId": nil, "providerTurnId": nil, "nativeItemRef": nil, "parentItemId": nil,
		"ordinal": r["ordinal"], "status": "completed", "title": nil, "startedAt": created, "completedAt": updated, "updatedAt": updated, "messageId": id, "text": text}
	if r["is_streaming"] == int64(1) {
		item["status"] = "interrupted"
	}
	if ctx := legacyDecode("OrchestrationMessageContext", rawString(r, "context_json")); ctx != nil {
		m["context"] = ctx
		if role == "user" {
			item["context"] = ctx
		}
	}
	if role == "user" {
		item["type"] = "user_message"
		item["createdBy"] = actor
		item["creationSource"] = "server"
		item["attachments"] = attachments
		item["inputIntent"] = "turn_start"
	} else {
		item["type"] = "assistant_message"
		item["streaming"] = false
	}
	_, err := tx.Exec(`INSERT INTO orchestration_v2_projection_messages(message_id,thread_id,role,streaming,created_at,updated_at,payload_json,search_text)
 VALUES(?,?,?,0,?,?,?,?) ON CONFLICT(message_id) DO UPDATE SET thread_id=excluded.thread_id,run_id=NULL,node_id=NULL,role=excluded.role,
 streaming=0,created_at=excluded.created_at,updated_at=excluded.updated_at,payload_json=excluded.payload_json,search_text=excluded.search_text`, id, thread, role, created, updated, jsonValue(m), messageSearchText(text))
	if err != nil {
		return &projectionWriteError{"message.updated", err}
	}
	if _, err = appendThreadEvent(tx, "migration:v1:message:"+id, thread, "", "message.updated", updated, m, object{}); err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO orchestration_v2_projection_turn_items(turn_item_id,thread_id,ordinal,type,status,updated_at,payload_json)
 VALUES(?,?,?,?,?,?,?) ON CONFLICT(turn_item_id) DO UPDATE SET thread_id=excluded.thread_id,run_id=NULL,node_id=NULL,
 provider_thread_id=NULL,provider_turn_id=NULL,parent_item_id=NULL,ordinal=excluded.ordinal,type=excluded.type,status=excluded.status,
 updated_at=excluded.updated_at,payload_json=excluded.payload_json,inline_work_output=0`, itemID, thread, r["ordinal"], item["type"], item["status"], updated, jsonValue(item))
	if err != nil {
		return &projectionWriteError{"turn-item.updated", err}
	}
	_, err = appendThreadEvent(tx, itemID, thread, "", "turn-item.updated", updated, item, object{})
	return err
}
