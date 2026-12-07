package server

import (
	"cmp"
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

//go:embed mcp_secret_request.json
var secretRequestSchemaJSON []byte

var secretRequestSchema = sync.OnceValue(func() object {
	var tool object
	if err := json.Unmarshal(secretRequestSchemaJSON, &tool); err != nil {
		panic(err)
	}
	return tool
})

var secretRequestField = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,31}$`)

func secretRequestArguments(args object) error {
	for _, field := range []string{"label", "reason", "url", "placeholder", "clientRequestId"} {
		if value := args[field]; value != nil || field == "label" || field == "reason" {
			text, ok := value.(string)
			if !ok || text == "" || strings.Trim(text, jsWhitespace) != text {
				return fmt.Errorf("%s must be a trimmed non-empty string", field)
			}
		}
	}
	if raw := rawString(args, "url"); raw != "" {
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return errors.New("url must be an HTTP or HTTPS URL")
		}
	}
	if delivery := args["delivery"]; delivery != nil && delivery != "file" && delivery != "secretRef" {
		return errors.New("delivery must be file or secretRef")
	}
	if ms := args["timeoutMs"]; ms != nil {
		n, ok := ms.(float64)
		if !ok || n < 1000 || n > 3_600_000 || n != math.Trunc(n) {
			return errors.New("timeoutMs must be an integer from 1000 to 3600000")
		}
	}
	if value := args["value"]; value != nil {
		text, ok := value.(string)
		if !ok || text == "" || args["delivery"] == "secretRef" || args["fields"] != nil {
			return errors.New("a pasted value must be a non-empty string and is saved as a single file")
		}
	}
	if args["fields"] == nil {
		return nil
	}
	fields, ok := args["fields"].([]any)
	if !ok || len(fields) == 0 || len(fields) > 8 || args["delivery"] == "secretRef" {
		return errors.New("fields requires 1 to 8 inputs and file delivery")
	}
	used := make(map[string]bool, len(fields))
	for _, entry := range fields {
		field := asObject(entry)
		name, label := rawString(field, "name"), rawString(field, "label")
		if !secretRequestField.MatchString(name) || used[name] || label == "" || strings.Trim(label, jsWhitespace) != label {
			return errors.New("fields requires distinct field names and trimmed labels")
		}
		if placeholder := field["placeholder"]; placeholder != nil {
			text, ok := placeholder.(string)
			if !ok || text == "" || strings.Trim(text, jsWhitespace) != text {
				return errors.New("field placeholders must be trimmed non-empty strings")
			}
		}
		if _, ok := field["secret"].(bool); field["secret"] != nil && !ok {
			return errors.New("field secret must be a boolean")
		}
		used[name] = true
	}
	return nil
}

func lookupSecretCard(q queryer, thread, id string) (object, error) {
	rows, err := storedObjects(q, "OrchestrationV2TurnItemJson", `SELECT i.payload_json
	 FROM orchestration_v2_projection_turn_items i
	 JOIN orchestration_v2_projection_threads t ON i.thread_id=t.thread_id
	 WHERE i.thread_id=? AND i.turn_item_id=? AND i.type='secret_request' AND t.deleted_at IS NULL`, thread, id)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return rows[0], nil
}

func secretRunActive(q queryer, card object) (bool, error) {
	var active bool
	err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_runs r
	 WHERE r.thread_id=?1 AND r.run_id=?2 AND json_extract(r.payload_json,'$.rootNodeId')=?3
	  AND r.status IN ('starting','running','waiting')
	  AND NOT EXISTS(SELECT 1 FROM orchestration_v2_projection_turn_items i
	    WHERE i.run_id=r.run_id AND i.type='run_interrupt_request'))`,
		card["threadId"], card["runId"], card["nodeId"],
	).Scan(&active)
	return active, err
}

func requestSecretRun(q queryer, caller mcpCaller) (object, error) {
	runs, err := storedObjects(q, "OrchestrationV2RunJson", `SELECT payload_json FROM orchestration_v2_projection_runs
	 WHERE thread_id=? AND status IN ('starting','running','waiting') ORDER BY ordinal DESC LIMIT 1`, caller.thread)
	if err != nil || len(runs) == 0 {
		return nil, err
	}
	run := runs[0]
	if run["rootNodeId"] == nil || run["providerInstanceId"] != caller.provider {
		return nil, nil
	}
	return run, nil
}

func (s *Server) beginSecretRequest(ctx context.Context, caller mcpCaller, args object) (object, error) {
	thread := caller.thread
	lock := s.lockQueue(thread)
	defer lock.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	run, err := requestSecretRun(tx, caller)
	if err != nil || run == nil {
		return nil, err
	}
	key := rawString(args, "clientRequestId")
	if key == "" {
		key = uuid.NewString()
	}
	id := "turn-item:secret-request:" + launchIDPart(thread) + ":" + launchIDPart(rawString(run, "id")+":"+key)
	existing, err := lookupSecretCard(tx, thread, id)
	if err != nil || existing != nil {
		return existing, err
	}
	at := now()
	card := object{
		"id": id, "type": "secret_request", "threadId": thread, "runId": run["id"], "nodeId": run["rootNodeId"],
		"providerThreadId": run["providerThreadId"], "providerTurnId": nil, "nativeItemRef": nil, "parentItemId": nil,
		"status": "waiting", "secretStatus": "pending", "startedAt": at, "updatedAt": at, "completedAt": nil,
		"title": args["label"], "label": args["label"], "reason": args["reason"],
	}
	for _, k := range []string{"url", "placeholder", "fields"} {
		if args[k] != nil {
			card[k] = args[k]
		}
	}
	if args["delivery"] == "file" || args["fields"] != nil {
		card["delivery"] = "file"
	}
	var turnID *string
	if err := tx.QueryRow(`SELECT provider_turn_id FROM orchestration_v2_projection_provider_turns
	 WHERE run_attempt_id=? ORDER BY ordinal DESC LIMIT 1`, run["activeAttemptId"]).Scan(&turnID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if turnID != nil {
		card["providerTurnId"] = *turnID
	}
	active, err := secretRunActive(tx, card)
	if err != nil || !active {
		return nil, err
	}
	if err := s.commitSecretCard(tx, card, caller.provider); err != nil {
		return nil, err
	}
	return card, nil
}

func (s *Server) commitSecretCard(tx *sql.Tx, card object, instance any) error {
	thread, at := rawString(card, "threadId"), rawString(card, "updatedAt")
	meta := changeMeta(card["runId"], card["nodeId"], instance, nil)
	if card["secretStatus"] == "saved" {
		row, err := threadRow(tx, thread)
		if err != nil {
			return err
		}
		if row["snoozedUntil"] != nil {
			row["snoozedUntil"], row["snoozedAt"], row["updatedAt"] = nil, nil, at
			if err := storeSystemThreadChange(tx, thread, threadChange{"thread.unsnoozed", at, row, meta, row}); err != nil {
				return err
			}
		}
	}
	if err := storeSystemThreadChange(tx, thread, threadChange{"turn-item.updated", at, card, meta, nil}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.signalStream("thread/"+thread, false)
	s.signalStream("shell", false)
	return nil
}

func endSecretCard(card object, status string) {
	at := now()
	card["secretStatus"], card["status"], card["completedAt"], card["updatedAt"] = status, "cancelled", at, at
	if status == "saved" {
		card["status"] = "completed"
	}
}

func (s *Server) cancelSecretCard(thread, id string) (object, error) {
	lock := s.lockQueue(thread)
	defer lock.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	card, err := lookupSecretCard(tx, thread, id)
	if err != nil || card == nil || card["secretStatus"] != "pending" {
		return card, err
	}
	endSecretCard(card, "cancelled")
	return card, s.commitSecretCard(tx, card, nil)
}

func (s *Server) waitSecretCard(ctx context.Context, card object) (object, string, error) {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	thread, id := rawString(card, "threadId"), rawString(card, "id")
	for {
		if status := rawString(card, "secretStatus"); status != "pending" {
			return card, cmp.Or(status, "cancelled"), nil
		}
		active, err := secretRunActive(s.exportReaders, card)
		if err != nil || !active {
			return card, "cancelled", err
		}
		select {
		case <-ctx.Done():
			return card, "timed_out", nil
		case <-ticker.C:
			card, err = lookupSecretCard(s.exportReaders, thread, id)
			if err != nil {
				return nil, "cancelled", err
			}
		}
	}
}

var secretUnsavedNotes = map[string]string{
	"declined":  "The user declined. Don't ask for it in chat or another way; say what's blocked and go on without it.",
	"cancelled": "The card closed with the run. Ask again with a new clientRequestId only if the secret is still needed.",
	"timed_out": "No answer in time. Don't ask in chat; ask again with a new clientRequestId only if it is still needed.",
}

func (s *Server) mcpRequestSecret(ctx context.Context, caller mcpCaller, args object) object {
	if failure := secretRequestArguments(args); failure != nil {
		return mcpToolFailure("invalid_request", failure.Error())
	}
	thread, refusal := s.mcpActiveCaller(ctx, caller, true)
	if refusal != nil {
		return mcpQueueError(refusal)
	}
	s.sweepRequestSecrets()
	if value := rawString(args, "value"); value != "" {
		run, err := requestSecretRun(s.exportReaders, caller)
		if err != nil {
			return mcpToolFailure("orchestration_error", "Could not read the active run.")
		}
		if run == nil {
			return mcpToolFailure("parent_not_active", "Asking for a secret requires an active run owned by this MCP provider session.")
		}
		key := cmp.Or(rawString(args, "clientRequestId"), uuid.NewString())
		id := "pasted\x00" + caller.namespace + "\x00" + key
		path, err := s.storeCardSecret(caller.thread, id, "", rawString(thread, "projectId"), value, true)
		if err != nil {
			return mcpToolFailure("orchestration_error", "Could not store the secret.")
		}
		return mcpToolResult(jsJSON(object{"status": "saved", "file": path}))
	}
	card, err := s.beginSecretRequest(ctx, caller, args)
	if err != nil {
		return mcpToolFailure("orchestration_error", "Could not record the secret request.")
	}
	if card == nil {
		return mcpToolFailure("parent_not_active", "Asking for a secret requires an active run owned by this MCP provider session.")
	}
	ms := cmp.Or(queueNumber(args, "timeoutMs"), 600_000)
	wait, cancel := context.WithTimeout(ctx, time.Duration(ms)*time.Millisecond)
	defer cancel()
	final, status, err := s.waitSecretCard(wait, card)
	if status == "timed_out" || status == "cancelled" {
		closed, closeErr := s.cancelSecretCard(caller.thread, rawString(card, "id"))
		if closeErr != nil {
			return mcpToolFailure("orchestration_error", "Could not close the secret request.")
		}
		if finished := rawString(closed, "secretStatus"); finished == "saved" || finished == "declined" {
			final, status, err = closed, finished, nil
		}
	}
	if err != nil {
		return mcpToolFailure("orchestration_error", "Unable to read the secret request.")
	}
	if status != "saved" {
		return mcpToolResult(jsJSON(object{"status": status, "note": secretUnsavedNotes[status]}))
	}
	result, err := s.savedSecretResult(final)
	if err != nil {
		return mcpToolFailure("orchestration_error", "The user saved the secret, but it could not be read. Ask again with a new clientRequestId.")
	}
	return mcpToolResult(jsJSON(result))
}
