package server

import (
	"context"
	"database/sql"
	"errors"
	"math"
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
		keep, err = retainedAttachments(s.ctx, tx, thread)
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

func retainedAttachments(ctx context.Context, tx *sql.Tx, thread string) (map[string]bool, error) {
	files, err := filesInRuns(ctx, tx, thread, -1, math.MaxInt64)
	if err != nil {
		return nil, err
	}
	guest, err := queryIDs(ctx, tx, pendingGuestFiles, thread)
	if err != nil {
		return nil, err
	}
	keep := make(map[string]bool, len(files)+len(guest))
	for _, id := range append(files, guest...) {
		keep[id] = true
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
