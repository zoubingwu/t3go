package server

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

func (s *Server) prepareQueueAttachments(conn *sql.Conn, input object) (*attachmentClaim, error) {
	var replay bool
	err := conn.QueryRowContext(s.ctx, "SELECT EXISTS(SELECT 1 FROM orchestration_command_receipts WHERE command_id=?)", input["commandId"]).Scan(&replay)
	if err != nil {
		return nil, err
	}
	items := arrayField(input, "attachments")
	if !replay {
		for _, v := range items {
			a := asObject(v)
			if pendingParts(rawString(a, "id")) != nil {
				continue
			}
			if name := attachmentRelative(a); name != "" {
				if _, err := os.Stat(filepath.Join(s.attachmentDir(), name)); err != nil {
					detail := "Attachment '" + rawString(a, "name") + "' cannot be sent: attachment not found."
					return nil, attachmentClaimFailure(input, false, errors.New(detail))
				}
			}
		}
	}
	files, err := s.claimAttachments(input, items, false)
	if err != nil {
		return nil, err
	}
	if ctx := asObject(input["context"]); ctx != nil {
		input["context"] = remapMessageContext(ctx, items, files)
	}
	input["attachments"] = files.items
	return files, nil
}

func (c *attachmentClaim) finishEdit(changed bool, err error) {
	if changed {
		return
	}
	if err == nil {
		c.release()
		return
	}
	var failure *rpcFailure
	if errors.As(err, &failure) && dispatchWasNotAccepted(rawString(asObject(failure.value["cause"]), "name")) {
		c.release()
	}
}

func signOutPrompt(message object, key string) bool {
	return len(arrayField(message, "attachments")) == 0 && strings.ToLower(strings.Trim(rawString(message, key), jsWhitespace)) == "/logout"
}

// An edit with no attachment field inherits the saved list. Bind the list that authorized the edit.
func (c *socket) editSignOutAllowed(f rpcFrame) (bool, error) {
	if c.scope("providers:manage") || !signOutPrompt(f.Payload, "text") {
		return true, nil
	}
	if f.Payload["attachments"] != nil {
		return c.allowed(f.ID, "providers:manage"), nil
	}
	var replay bool
	err := c.db.QueryRow("SELECT EXISTS(SELECT 1 FROM orchestration_command_receipts WHERE command_id=?)", f.Payload["commandId"]).Scan(&replay)
	if err != nil || replay {
		return replay, err
	}
	rows, err := queuedSignOutMessages(c.db, f.Payload["threadId"], f.Payload["runId"])
	if err != nil {
		return false, err
	}
	if len(rows) == 0 || len(arrayField(rows[0], "attachments")) == 0 {
		return c.allowed(f.ID, "providers:manage"), nil
	}
	f.Payload["attachments"] = rows[0]["attachments"]
	return true, nil
}

func queuedSignOutMessages(q queryer, thread, run any) ([]object, error) {
	return storedObjects(q, "OrchestrationV2ConversationMessageJson", `SELECT m.payload_json FROM orchestration_v2_projection_runs r
 JOIN orchestration_v2_projection_messages m ON m.thread_id=r.thread_id AND m.message_id=json_extract(r.payload_json,'$.userMessageId')
 WHERE r.thread_id=? AND r.run_id=? AND r.status='queued'`, thread, run)
}

func (c sidebarCommand) enqueueAttachmentCleanup(tx *sql.Tx) error {
	request := object{"type": "attachment.cleanup", "attachmentIds": c.edit.dropped, "skipReferenced": true}
	ts := now()
	_, err := tx.Exec(`INSERT INTO orchestration_v2_effect_outbox(effect_id,command_id,thread_id,effect_type,payload_json,status,attempt_count,available_at,created_at,updated_at)
 VALUES(?,?,?,'attachment.cleanup',?,'pending',0,?,?,?) ON CONFLICT(effect_id) DO NOTHING`,
		"effect:"+c.id+":attachment.cleanup", c.id, c.thread, jsonValue(request), ts, ts, ts)
	return err
}

func (s *Server) cleanupEffectAttachments(thread string, request object) error {
	// Keep new references and file removal ordered on the command writer.
	tx, err := s.db.BeginTx(s.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	keep := map[string]bool{}
	if request["skipReferenced"] == true {
		keep, err = retainedAttachments(tx, thread)
		if err != nil {
			return err
		}
	}
	for _, v := range arrayField(request, "attachmentIds") {
		id, _ := v.(string)
		if keep[id] || id == "" || normalizedAttachmentID(id) != id {
			continue
		}
		path, ext := storedAttachment(s.attachmentDir(), id)
		if path == "" && ext != "" {
			path = filepath.Join(s.attachmentDir(), id+"."+ext)
		}
		if path == "" {
			continue
		}
		for _, name := range []string{path, path + ".txt"} {
			if err := syscall.Unlink(name); err != nil && !os.IsNotExist(err) {
				return &os.PathError{Op: "unlink", Path: name, Err: err}
			}
		}
	}
	return tx.Commit()
}

func retainedAttachments(tx *sql.Tx, thread string) (map[string]bool, error) {
	keep := map[string]bool{}
	rows, err := tx.Query(`SELECT json_extract(a.value,'$.id') FROM orchestration_v2_projection_messages m,json_each(m.payload_json,'$.attachments') a
 WHERE m.thread_id=?1 UNION SELECT json_extract(a.value,'$.id') FROM orchestration_v2_projection_turn_items i,
 json_each(i.payload_json,'$.questionAnswer.attachmentsByQuestionId') q,json_each(q.value) a WHERE i.thread_id=?1 AND i.type='user_input_request'
 UNION SELECT json_extract(a.value,'$.id') FROM orchestration_v2_projection_threads t,json_each(t.payload_json,'$.guestShare.messages') m,
 json_each(m.value,'$.attachments') a WHERE t.thread_id=?1 AND json_extract(m.value,'$.status')='pending'`, thread)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id sql.NullString
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		if id.Valid {
			keep[id.String] = true
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	renders, err := objects(tx, `SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND type='dynamic_tool'
 AND (payload_json LIKE '%htmlRender%' OR payload_json LIKE '%t3McpApp%' OR payload_json LIKE '%preview_recording_stop%')`, thread)
	if err != nil {
		return nil, err
	}
	for _, item := range renders {
		id := renderAttachment(item)
		if parts := attachmentID.FindStringSubmatch(id); parts != nil && strings.ToLower(parts[1]) == attachmentSegment(thread) {
			keep[id] = true
		}
	}
	return keep, nil
}

func renderAttachment(item object) string {
	name := rawString(item, "toolName")
	out := compactToolOutput(item["output"])
	if out["isError"] != true && isHTMLRenderTool(name) {
		if id := rawString(asObject(out["htmlRender"]), "attachmentId"); id != "" {
			return id
		}
	}
	if app := asObject(out["t3McpApp"]); matchesAppTool(name, app) {
		return rawString(app, "attachmentId")
	}
	if matchesPreviewRecordingTool(name) {
		b := toolBudget{bytes: 16384, nodes: 128}
		v, failed := b.unpack(item["output"], 0)
		if !failed && !b.exceeded && boundedToolID(v["id"]) {
			return rawString(v, "id")
		}
	}
	return ""
}
