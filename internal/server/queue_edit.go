package server

import (
	"database/sql"
	"fmt"
	"maps"
	"regexp"
	"strings"
)

type queuedEdit struct {
	server  *Server
	dropped []string
}

var queuedSlashCommand = regexp.MustCompile(`^/[A-Za-z0-9_:-]+(?:[` + jsWhitespace + `]|$)`)
var queuedGoalCommand = regexp.MustCompile(`^/goal(?:[` + jsWhitespace + `]+([\s\S]*))?$`)

func queueInputs(tx *sql.Tx, thread string) ([]object, map[string]object, error) {
	runs, msgs, err := readQueueRows(tx, thread)
	if err == nil {
		err = holdRunAwaitingCapture(tx, runs)
	}
	return runs, msgs, err
}

func readQueueRows(tx *sql.Tx, thread string) ([]object, map[string]object, error) {
	runs, err := storedObjects(tx, "OrchestrationV2RunJson",
		"SELECT payload_json FROM orchestration_v2_projection_runs WHERE thread_id=? ORDER BY ordinal", thread)
	if err != nil {
		return nil, nil, err
	}
	messages, err := storedObjects(tx, "OrchestrationV2ConversationMessageJson",
		"SELECT payload_json FROM orchestration_v2_projection_messages WHERE thread_id=? AND role='user' ORDER BY created_at,message_id", thread)
	if err != nil {
		return nil, nil, err
	}
	byID := make(map[string]object, len(messages))
	for _, m := range messages {
		byID[rawString(m, "id")] = m
	}
	return runs, byID, nil
}

func recordWithField(rows []object, key string, value any) object {
	for _, r := range rows {
		if r[key] == value {
			return r
		}
	}
	return nil
}

func (c sidebarCommand) editQueue(tx *sql.Tx, thread, input object, ts string) ([]threadChange, string, error) {
	runs, messages, err := queueInputs(tx, c.thread)
	if err != nil {
		return nil, "", err
	}
	items, err := storedObjects(tx, "OrchestrationV2TurnItemJson",
		"SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND type='user_message' ORDER BY ordinal,turn_item_id", c.thread)
	if err != nil {
		return nil, "", err
	}
	id := rawString(input, "runId")
	run := recordWithField(runs, "id", id)
	if run["status"] != "queued" {
		return nil, "Run " + id + " is not queued.", nil
	}
	msg := messages[rawString(run, "userMessageId")]
	switch {
	case msg == nil:
		return nil, "Queued run " + id + " has no user message.", nil
	case msg["delegatedCompletion"] != nil || msg["notification"] != nil:
		return nil, "Automatic completion deliveries cannot be edited.", nil
	case asObject(msg["context"])["guest"] != nil:
		return nil, "A guest's message cannot be edited. Cancel it instead.", nil
	}
	selection := asObject(input["modelSelection"])
	current := asObject(run["modelSelection"])
	if msg["followsThreadSelection"] == true {
		current = asObject(thread["modelSelection"])
	}
	if selection != nil {
		current = selection
	}
	attachments := arrayField(msg, "attachments")
	old := attachments
	if input["attachments"] != nil {
		attachments = arrayField(input, "attachments")
	}
	text := strings.Trim(rawString(input, "text"), jsWhitespace)
	if cause, detail := c.validateQueuePrompt(c.edit.server, text, attachments, current, run); cause != nil {
		return nil, "", c.failure(cause, detail)
	} else if detail != "" {
		return nil, detail, nil
	}
	meta := changeMeta(run["id"], run["rootNodeId"], run["providerInstanceId"], nil)
	changes := []threadChange{}
	unpark := run["steerWhenReadyRunId"] != nil && (c.mcp.forbidsParkedSteer() || len(attachments) == 0 && queuedSlashCommand.MatchString(text))
	if selection != nil || unpark {
		if selection != nil {
			run["providerInstanceId"], run["modelSelection"] = selection["instanceId"], selection
			delete(msg, "followsThreadSelection")
		}
		if unpark {
			delete(run, "steerWhenReadyRunId")
		}
		changes = append(changes, threadChange{kind: "run.updated", at: ts, payload: run, meta: changeMeta(run["id"], run["rootNodeId"], run["providerInstanceId"], nil)})
	}
	update := func(kind string, p object) {
		p["text"], p["updatedAt"] = input["text"], ts
		if input["attachments"] != nil {
			p["attachments"] = attachments
		}
		if ctx := asObject(input["context"]); ctx != nil {
			p["context"] = ctx
		}
		if ctx := asObject(p["context"]); ctx["guest"] != nil {
			ctx = maps.Clone(ctx)
			delete(ctx, "guest")
			p["context"] = ctx
		}
		changes = append(changes, threadChange{kind: kind, at: ts, payload: p, meta: meta})
	}
	update("message.updated", msg)
	if item := recordWithField(items, "messageId", msg["id"]); item != nil {
		update("turn-item.updated", item)
	}
	kept := map[string]bool{}
	for _, v := range attachments {
		kept[rawString(asObject(v), "id")] = true
	}
	for _, v := range old {
		if id := rawString(asObject(v), "id"); !kept[id] {
			c.edit.dropped = append(c.edit.dropped, id)
		}
	}
	return changes, "", nil
}

func (c sidebarCommand) validateQueuePrompt(s *Server, text string, attachments []any, model, run object) (object, string) {
	goal := queuedGoalCommand.FindStringSubmatch(text)
	if len(attachments) > 0 {
		goal = nil
	}
	if goal != nil {
		control := strings.ToLower(strings.Trim(goal[1], jsWhitespace))
		switch control {
		case "", "edit", "clear", "pause", "resume":
			instance := rawString(model, "instanceId")
			driver := instance
			settings, _ := readSettingsData(s.settingsPath())
			instanceConfig := asObject(asObject(settings["providerInstances"])[instance])
			if configured := rawString(instanceConfig, "driver"); configured != "" {
				driver = configured
			}
			if driver == "claudeAgent" && (control == "pause" || control == "resume") {
				return nil, "Claude goals cannot be paused or resumed. Send /goal clear to remove the goal."
			}
			if instanceConfig == nil && instance != "codex" && instance != "claudeAgent" {
				detail := fmt.Sprintf("No orchestration provider adapter is registered for %s.", instance)
				return c.dispatchCause(namedCause("ProviderAdapterRegistryLookupError", detail, nil)), detail
			}
		}
	}
	if schema := asObject(run["outputSchema"]); schema != nil {
		if goal != nil || len(attachments) == 0 && (strings.EqualFold(text, "/compact") || strings.EqualFold(text, "/logout")) {
			return nil, "A command cannot be asked for a result. Ask for it in a message."
		}
		if legacyEncodedLength(schema) > 32000 {
			return nil, "The output schema is larger than 32000 characters."
		}
		if !usableOutputSchema(schema) {
			return nil, "The output schema is not a usable JSON Schema."
		}
	}
	return nil, ""
}
