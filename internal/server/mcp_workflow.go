package server

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
)

//go:embed mcp_workflow_tool.json
var workflowToolJSON []byte
var workflowToolSchema = sync.OnceValue(func() object {
	var tool object
	if err := json.Unmarshal(workflowToolJSON, &tool); err != nil {
		panic(err)
	}
	return tool
})

var workflowFields = strings.Fields("action workflow input idempotencyKey runId status tag subject kind wait key channel value signalId reason before limit")
var workflowActions = strings.Fields("list read questions store hooks start signal resume cancel withdraw store_set store_delete")
var workflowStatuses = strings.Fields("running waiting paused completed stopped skipped cancelled")

func validateWorkflowArgs(args object) string {
	var issues []string
	for _, key := range workflowFields {
		v, ok := args[key]
		s, isString := v.(string)
		msg := ""
		switch {
		case key == "action" && !ok:
			msg = "Missing key"
		case !ok || key != "action" && v == nil:
			if key != "value" && key != "input" {
				delete(args, key)
			}
		case key == "input" || key == "value":
		case key == "action" || key == "status":
			choices := workflowActions
			if key == "status" {
				choices = workflowStatuses
			}
			if !slices.Contains(choices, s) {
				msg = `Expected "` + strings.Join(choices, `" | "`) + `"`
				if key != "action" && !isString {
					msg += " | null"
				}
			}
		case key == "limit":
			if n, ok := v.(float64); !ok || n < 1 || n > 500 || n != float64(int(n)) {
				msg = "Expected an integer from 1 to 500"
			}
		case !isString:
			msg = "Expected string | null"
		case key == "reason":
		case slices.Contains([]string{"workflow", "idempotencyKey", "runId", "signalId", "before"}, key):
			s = strings.Trim(s, jsWhitespace)
			args[key] = s
			if s == "" {
				msg = "Expected a non-blank string"
			}
		case strings.Trim(s, jsWhitespace) == "":
			msg = "Expected a non-blank string"
		}
		if msg != "" {
			issues = append(issues, msg+"\n  at ["+jsJSON(key)+"]")
		}
	}
	return strings.Join(issues, "\n")
}

const workflowOwnerAction = "start or change workflow runs, or read hook paths"

func (s *Server) workflowWriteAccess(ctx context.Context, caller mcpCaller) object {
	_, limits, err := s.mcpLinkCaller(ctx, caller, true)
	if err != nil {
		return mcpToolFailure(err.code, err.message)
	}
	if link := limits.link; link != nil && link["access"] != "full-access" {
		return mcpToolFailure("capability_denied", "This work was started from "+rawString(link, "label")+" through a linked environment, so it cannot "+workflowOwnerAction+". A link paired with full access is not limited this way.")
	}
	ceiling := "full-access"
	if s.policy != nil {
		if mode := rawString(asObject(s.policy.data["limits"]), "maxRuntimeMode"); mode != "" {
			ceiling = mode
		}
	}
	if slices.Index(mcpRuntimeModes, limits.mode) < slices.Index(mcpRuntimeModes, ceiling) || limits.interaction != "default" {
		return mcpToolFailure("capability_denied", "Only a caller with "+ceiling+"/default access can "+workflowOwnerAction+", because that work picks its own modes. This caller is limited to "+limits.mode+"/"+limits.interaction+".")
	}
	return nil
}

func (s *Server) mcpWorkflow(ctx context.Context, caller mcpCaller, args object, body []byte) object {
	action := rawString(args, "action")
	if !slices.Contains([]string{"read", "list", "questions", "store"}, action) {
		if failure := s.workflowWriteAccess(ctx, caller); failure != nil {
			return failure
		}
	}
	var required []string
	switch action {
	case "start":
		required = []string{"workflow", "idempotencyKey"}
	case "read", "cancel", "resume":
		required = []string{"runId"}
	case "withdraw":
		required = []string{"runId", "wait"}
	case "store_set":
		required = []string{"key", "value"}
	case "store_delete":
		required = []string{"key"}
	case "signal":
		required = []string{"value"}
	}
	for _, key := range required {
		if _, ok := args[key]; !ok {
			return mcpToolFailure("invalid_request", "This action needs `"+key+"`.")
		}
	}
	if action == "signal" {
		byRun := args["runId"] != nil || args["wait"] != nil
		byChannel := args["workflow"] != nil || args["channel"] != nil
		if byRun && byChannel {
			return mcpToolFailure("invalid_request", "Address a signal with `runId` and `wait`, or with `workflow` and `channel`, not both.")
		}
		if !(args["runId"] != nil && args["wait"] != nil || args["workflow"] != nil && args["channel"] != nil) {
			return mcpToolFailure("invalid_request", "Address a signal with `runId` and `wait`, or `workflow` and `channel`.")
		}
	}
	var result object
	var err error
	if action == "read" {
		result, err = s.workflowRun(ctx, rawString(args, "runId"))
		delete(result, "references")
	} else {
		result, err = s.workflowAction(ctx, action, args, body, caller.label)
	}
	if err != nil {
		var refused *rpcFailure
		if errors.As(err, &refused) {
			return mcpToolFailure("invalid_request", err.Error())
		}
		return mcpToolFailure("orchestration_error", "The operation could not be completed.")
	}
	return mcpToolResult(workflowResultJSON(result))
}

func (s *Server) workflowAction(ctx context.Context, action string, args object, body []byte, clientLabel string) (object, error) {
	defs, loaded, err := s.workflowQueryDefinitions()
	if err != nil {
		return nil, err
	}
	switch action {
	case "store", "store_set", "store_delete":
		return s.workflowStore(ctx, action, loaded, rawString(args, "key"), rawObjectField(rawObjectField(rawObjectField(body, "params"), "arguments"), "value"))
	case "list", "questions":
		key := "runs"
		if action == "questions" {
			key = "questions"
		}
		if !loaded {
			if action == "list" && (args["before"] != nil || args["limit"] != nil) {
				if before := rawString(args, "before"); before != "" {
					return nil, workflowError("No run " + before + " to list after.")
				}
				return object{"runs": []object{}, "more": false}, nil
			}
			return object{key: []object{}}, nil
		}
		tx, err := s.exportReaders.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		var rows []object
		if action == "questions" {
			filter := ""
			var params []any
			if kind, ok := args["kind"].(string); ok {
				filter = "AND json_extract(w.request_json,'$.kind')=?"
				params = []any{kind}
			}
			rows, err = workflowQuestions(tx, filter, params...)
		} else {
			rows, err = workflowList(tx, args)
			for _, r := range rows {
				projectWorkflowRun(r, defs)
			}
		}
		if err != nil {
			return nil, err
		}
		result := object{key: rows}
		if action == "list" && (args["limit"] != nil || args["before"] != nil) {
			limit := workflowPageSize(args)
			result["more"] = len(rows) > limit
			result[key] = rows[:min(len(rows), limit)]
		}
		return result, tx.Commit()
	case "hooks":
		return s.workflowHooks(ctx)
	}
	if !loaded {
		return nil, workflowError(workflowEmpty)
	}
	if action == "signal" {
		value, err := legacyJSONStringify(rawObjectField(rawObjectField(rawObjectField(body, "params"), "arguments"), "value"))
		if err != nil {
			return nil, err
		}
		stamp := object{"answeredAt": now()}
		if clientLabel != "" {
			stamp["answeredBy"] = clientLabel
		}
		return s.deliverWorkflowSignal(ctx, workflowSignal{args: args, value: json.RawMessage(value), sender: stamp}, defs)
	}
	if action == "start" {
		input := rawObjectField(rawObjectField(rawObjectField(body, "params"), "arguments"), "input")
		if len(input) == 0 {
			input = json.RawMessage("{}")
		}
		args["input"] = input
	}
	return s.workflowControl(ctx, action, args, defs, clientLabel)
}

const workflowEmpty = "This server defines no workflows yet. Add a file to the workflows folder of its T3 home."

func workflowList(tx *sql.Tx, args object) ([]object, error) {
	var where []string
	var params []any
	if status, ok := args["status"].(string); ok {
		where = append(where, "status=?")
		params = append(params, status)
	}
	if tag, ok := args["tag"].(string); ok {
		where = append(where, "EXISTS (SELECT 1 FROM json_each(tags_json) WHERE value=?)")
		params = append(params, tag)
	}
	if subject, ok := args["subject"].(string); ok {
		where = append(where, "(subject_url=? OR subject_key=?)")
		params = append(params, subject, subject)
	}
	if args["limit"] != nil || args["before"] != nil {
		if args["status"] == nil {
			where = append(where, "NOT (status='skipped' AND parent_run_id IS NULL)")
		}
		if before := rawString(args, "before"); before != "" {
			if err := checkWorkflowCursor(tx, before); err != nil {
				return nil, err
			}
			where = append(where, workflowBefore)
			params = append(params, before)
		}
		params = append(params, workflowPageSize(args)+1)
		return objects(tx, workflowRunSelect+" WHERE "+strings.Join(where, " AND ")+" ORDER BY started_at DESC,rowid DESC LIMIT ?", params...)
	}
	if len(where) == 0 {
		return objects(tx, workflowRunSelect+workflowRecentFilter)
	}
	query := workflowRunSelect + " WHERE " + strings.Join(where, " AND ")
	const recent = " ORDER BY started_at DESC,rowid DESC LIMIT 500"
	if args["status"] != nil {
		return objects(tx, query+recent, params...)
	}
	const skipped = "(status='skipped' AND parent_run_id IS NULL)"
	rows, err := objects(tx, query+" AND NOT "+skipped+recent, params...)
	if err != nil {
		return nil, err
	}
	extra, err := objects(tx, query+" AND "+skipped+recent, params...)
	if err != nil {
		return nil, err
	}
	rows = append(rows, extra...)
	slices.SortStableFunc(rows, func(a, b object) int { return strings.Compare(rawString(b, "startedAt"), rawString(a, "startedAt")) })
	return rows, nil
}

func (s *Server) workflowStore(ctx context.Context, action string, loaded bool, key string, raw []byte) (object, error) {
	if !loaded {
		if action == "store" {
			return object{"entries": []json.RawMessage{}}, nil
		}
		return nil, workflowError(workflowEmpty)
	}
	db := s.exportReaders
	if action != "store" {
		db = s.db
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: action == "store"})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	switch action {
	case "store_set":
		var value string
		value, err = legacyJSONStringify(raw)
		if err == nil {
			_, err = tx.ExecContext(ctx, setWorkflowEntry, key, value, now())
		}
	case "store_delete":
		_, err = tx.ExecContext(ctx, "DELETE FROM workflow_store WHERE key=?", key)
	}
	if err != nil {
		return nil, err
	}
	rows, err := workflowEntries(ctx, tx, key)
	if err != nil {
		return nil, err
	}
	entries := make([]json.RawMessage, 0, len(rows))
	for _, r := range rows {
		entries = append(entries, json.RawMessage(orderedIdentityJSON(object{"key": r.Key, "value": json.RawMessage(r.ValueJSON)}, "key", "value")))
	}

	return object{"entries": entries}, tx.Commit()
}

func workflowResultJSON(result object) string {
	order := map[string]string{"run": "runId workflow version title status detail result pauses retired resumesAt parentRunId parentStep tags subject startedAt updatedAt endedAt", "steps": "name kind status attempts detail threadId environmentId result said ahead startedAt endedAt", "questions": "runId name request kind askedAt thread", "hooks": "workflow name path"}
	order["runs"] = order["run"]
	for key, sequence := range order {
		fields := strings.Fields(sequence)
		switch rows := result[key].(type) {
		case object:
			result[key] = json.RawMessage(orderedIdentityJSON(rows, fields...))
		case []object:
			out := make([]json.RawMessage, 0, len(rows))
			for _, r := range rows {
				if sub := asObject(r["subject"]); sub != nil {
					r["subject"] = json.RawMessage(orderedIdentityJSON(sub, "kind", "key", "address", "title", "url"))
				}
				if thread := asObject(r["thread"]); thread != nil {
					r["thread"] = json.RawMessage(orderedIdentityJSON(thread, "threadId", "environmentId"))
				}
				out = append(out, json.RawMessage(orderedIdentityJSON(r, fields...)))
			}
			result[key] = out
		}
	}
	return orderedIdentityJSON(result, "run", "steps", "runs", "more", "questions", "hooks", "entries", "delivery", "alreadyDelivered", "withdrawal")
}
