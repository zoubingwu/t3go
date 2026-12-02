package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
)

type queryer interface {
	Query(string, ...any) (*sql.Rows, error)
	QueryRow(string, ...any) *sql.Row
}

func objects(q queryer, query string, args ...any) ([]object, error) {
	return storedObjects(q, "", query, args...)
}
func storedObjects(q queryer, schema, query string, args ...any) ([]object, error) {
	rows, e := q.Query(query, args...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	all := []object{}
	for rows.Next() {
		var raw []byte
		if e = rows.Scan(&raw); e != nil {
			return nil, e
		}
		var o object
		if schema != "" {
			o, _ = decodeStoredJSON(schema, raw).(object)
			if o == nil {
				return nil, &projectionSchemaError{schema, raw}
			}
		} else if e = json.Unmarshal(raw, &o); e != nil {
			return nil, e
		}
		all = append(all, o)
	}
	return all, rows.Err()
}
func saveThreadProjection(tx *sql.Tx, t object) error {
	_, err := tx.Exec(`INSERT INTO orchestration_v2_projection_threads(thread_id,project_id,title,default_provider,provider_instance_id,runtime_mode,interaction_mode,active_provider_thread_id,created_at,updated_at,archived_at,deleted_at,payload_json)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(thread_id) DO UPDATE SET project_id=excluded.project_id,title=excluded.title,
 default_provider=excluded.default_provider,provider_instance_id=excluded.provider_instance_id,runtime_mode=excluded.runtime_mode,
 interaction_mode=excluded.interaction_mode,active_provider_thread_id=excluded.active_provider_thread_id,created_at=excluded.created_at,
 updated_at=excluded.updated_at,archived_at=excluded.archived_at,deleted_at=excluded.deleted_at,payload_json=excluded.payload_json`,
		t["id"], t["projectId"], t["title"], t["providerInstanceId"], t["providerInstanceId"], t["runtimeMode"], t["interactionMode"], t["activeProviderThreadId"], t["createdAt"], t["updatedAt"], t["archivedAt"], t["deletedAt"], jsonValue(t))
	return err
}

func threadRow(q queryer, id string) (object, error) {
	var raw []byte
	if e := q.QueryRow("SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id=?", id).Scan(&raw); e != nil {
		return nil, e
	}
	var t object
	e := json.Unmarshal(raw, &t)
	return t, e
}

// The endpoint accepts arbitrary IDs, including archived threads and repeated IDs.
func (s *Server) threadLinks(payload object, metadata bool) (object, error) {
	field, present := payload["threadIds"]
	if !present {
		return nil, errors.New("Missing key\n  at [\"threadIds\"]")
	}
	raw, ok := field.([]any)
	if !ok {
		return nil, errors.New("Expected array\n  at [\"threadIds\"]")
	}
	ids := make([]string, 0, len(raw))
	for i, value := range raw {
		id, ok := value.(string)
		if !ok {
			return nil, fmt.Errorf("Expected string\n  at [\"threadIds\"][%d]", i)
		}
		id = strings.TrimFunc(id, func(r rune) bool { return (unicode.IsSpace(r) && r != '\u0085') || r == '\ufeff' })
		if id == "" {
			return nil, fmt.Errorf("Expected a non-blank string\n  at [\"threadIds\"][%d]", i)
		}
		ids = append(ids, id)
	}
	result := object{}
	if len(ids) == 0 {
		return result, nil
	}
	// json_each uses one bind parameter even for large batches of IDs.
	rows, err := s.db.Query(`SELECT thread_id,title,project_id FROM orchestration_v2_projection_threads
 WHERE deleted_at IS NULL AND thread_id IN (SELECT value FROM json_each(?))`, jsonValue(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, title string
		var project *string
		if err := rows.Scan(&id, &title, &project); err != nil {
			return nil, err
		}
		if metadata {
			result[id] = object{"title": title, "projectId": project}
		} else {
			result[id] = title
		}
	}
	return result, rows.Err()
}

func threadSequence(q queryer, id string) (int64, error) {
	var seq int64
	e := q.QueryRow("SELECT COALESCE(MAX(sequence),0) FROM orchestration_events WHERE aggregate_kind='thread' AND stream_id=? AND application_event_version=2", id).Scan(&seq)
	return seq, e
}

var collections = []struct{ field, table, sort, schema string }{
	{"runs", "runs", "ordinal", "OrchestrationV2RunJson"},
	{"attempts", "run_attempts", "run_id,attempt_ordinal", "OrchestrationV2RunAttemptJson"},
	{"nodes", "nodes", "coalesce(started_at,''),node_id", "OrchestrationV2ExecutionNodeJson"},
	{"subagents", "subagents", "coalesce(started_at,''),subagent_id", "OrchestrationV2SubagentJson"},
	{"providerSessions", "provider_sessions", "updated_at,provider_session_id", "OrchestrationV2ProviderSessionJson"},
	{"providerThreads", "provider_threads", "coalesce(first_run_ordinal,0),provider_thread_id", "OrchestrationV2ProviderThreadJson"},
	{"providerTurns", "provider_turns", "provider_thread_id,ordinal", "OrchestrationV2ProviderTurnJson"},
	{"runtimeRequests", "runtime_requests", "created_at,runtime_request_id", "OrchestrationV2RuntimeRequestJson"},
	{"messages", "messages", "created_at,message_id", "OrchestrationV2ConversationMessageJson"},
	{"plans", "plans", "plan_id", "OrchestrationV2PlanArtifact"},
	{"turnItems", "turn_items", "ordinal,turn_item_id", "OrchestrationV2TurnItemJson"},
	{"checkpointScopes", "checkpoint_scopes", "ordinal_within_parent,scope_id", "OrchestrationV2CheckpointScopeJson"},
	{"checkpoints", "checkpoints", "scope_id,ordinal_within_scope", "OrchestrationV2CheckpointJson"},
	{"contextHandoffs", "context_handoffs", "rowid", "OrchestrationV2ContextHandoffJson"},
	{"contextTransfers", "context_transfers", "rowid", "OrchestrationV2ContextTransferJson"},
}

func (s *Server) threadSnapshot(id string) (object, error) {
	if err := s.ensureLegacyTranscript(id); err != nil {
		return nil, err
	}
	tx, e := s.exportReaders.BeginTx(s.ctx, nil)
	if e != nil {
		return nil, e
	}
	defer tx.Rollback()
	proj, e := readSnapshotProjection(tx, id)
	if e != nil {
		return nil, e
	}
	seq, e := threadSequence(tx, id)
	if e != nil {
		return nil, e
	}
	return object{"snapshotSequence": seq, "projection": proj}, tx.Commit()
}

// A deleted source can still contribute inherited history to a live fork.
func readSnapshotProjection(tx *sql.Tx, id string) (object, error) {
	p, err := readThreadProjection(tx, id, map[string]bool{})
	if err == nil && asObject(p["thread"])["deletedAt"] != nil {
		return nil, sql.ErrNoRows
	}
	return p, err
}

func readThreadProjection(tx *sql.Tx, id string, seen map[string]bool) (object, error) {
	var raw []byte
	if e := tx.QueryRow("SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id=?", id).Scan(&raw); e != nil {
		return nil, e
	}
	t, _ := decodeStoredJSON("OrchestrationV2AppThreadJson", raw).(object)
	if t == nil {
		return nil, &projectionSchemaError{"OrchestrationV2AppThreadJson", raw}
	}
	proj := object{"thread": t, "updatedAt": t["updatedAt"]}
	if e := loadCollections(tx, id, proj); e != nil {
		return nil, e
	}
	if err := projectTimeline(tx, proj, seen); err != nil {
		return nil, err
	}
	return proj, nil
}

const taskProviderFilter = `(thread_id=?1 OR owner_node_id IN (SELECT node_id FROM orchestration_v2_projection_nodes WHERE thread_id=?1)
 OR provider_thread_id IN (SELECT provider_thread_id FROM orchestration_v2_projection_subagents WHERE thread_id=?1 AND provider_thread_id IS NOT NULL))`

func loadCollections(tx *sql.Tx, id string, proj object, fields ...string) error {
	for _, c := range collections {
		if len(fields) > 0 && !slices.Contains(fields, c.field) {
			continue
		}
		filter := "thread_id=?1"
		switch c.field {
		case "providerSessions":
			filter = "provider_session_id IN (SELECT provider_session_id FROM orchestration_v2_projection_provider_session_bindings WHERE thread_id=?1)"
		case "providerThreads":
			filter = taskProviderFilter
		case "contextTransfers":
			filter = "(source_thread_id=?1 OR target_thread_id=?1)"
		}
		rows, e := storedObjects(tx, c.schema, "SELECT payload_json FROM orchestration_v2_projection_"+c.table+" WHERE "+filter+" ORDER BY "+c.sort, id)
		if e != nil {
			return e
		}
		proj[c.field] = rows
	}
	return nil
}
func (s *Server) threadHTTP(w http.ResponseWriter, r *http.Request) {
	c, ok := s.require(w, r, "")
	if !ok {
		return
	}
	id, view := r.PathValue("thread"), r.PathValue("view")
	q := r.URL.Query()
	invalid := r.Header.Get("x-t3-orchestration-protocol") != "2"
	if view == "history" {
		switch q.Get("view") {
		case "activity", "conversation", "work":
		case "":
			invalid = invalid || q.Has("view")
		default:
			invalid = true
		}
		invalid = invalid || strings.Trim(q.Get("cursor"), jsWhitespace) == "" || (q.Has("throughEntryId") && strings.Trim(q.Get("throughEntryId"), jsWhitespace) == "")
	}
	var known []string
	switch view {
	case "history":
		known = []string{"cursor", "throughEntryId", "view", "deferWork", "compactIds"}
	case "bounded":
		known = []string{"deferWork", "compactTurnItems", "dedupeBodies", "compactIds"}
	}
	for _, k := range known {
		if len(q[k]) > 1 {
			invalid = true
		}
	}
	if invalid {
		w.WriteHeader(400)
		return
	}
	if !s.requireScope(w, c, "orchestration:read") {
		return
	}
	start := time.Now()
	var v object
	var e error
	endpoint := "threadSnapshot"
	switch view {
	case "":
		v, e = s.threadSnapshot(id)
		if e == nil {
			wireProjection(v["projection"].(object))
		}
	case "transcript":
		endpoint = "threadTranscript"
		v, e = s.threadTranscript(r.Context(), id)
	case "bounded":
		endpoint = "threadBoundedSnapshot"
		v, e = s.boundedSnapshot(id, snapshotOptions{deferWork: q.Get("deferWork") == "1", compactItems: q.Get("compactTurnItems") == "1", dedupe: q.Get("dedupeBodies") == "1", compactIDs: q.Get("compactIds") == "1"})
	case "history":
		endpoint = "threadHistoryPage"
		var cursor historyCursor
		cursor, e = decodeCursor(strings.Trim(q.Get("cursor"), jsWhitespace))
		if e == nil {
			v, e = s.historyPage(id, cursor, strings.Trim(q.Get("throughEntryId"), jsWhitespace), q.Get("view"), q.Get("deferWork") == "1")
		}
		if e == nil && q.Get("compactIds") == "1" {
			compactRecordIDs(v)
		}
	default:
		http.NotFound(w, r)
		return
	}
	traceID := func() string {
		return s.trace.span("environment.orchestration."+endpoint, start, true, s.traceRPC, object{"environment.endpoint": endpoint})
	}
	if errors.Is(e, errInvalidHistoryCursor) {
		response(w, 400, object{"_tag": "EnvironmentRequestInvalidError", "code": "invalid_request", "reason": "invalid_history_cursor", "traceId": traceID()})
		return
	}
	if errors.Is(e, errTranscriptTooLarge) {
		response(w, 400, object{"_tag": "EnvironmentRequestInvalidError", "code": "invalid_request", "reason": "thread_transcript_too_large", "traceId": traceID()})
		return
	}

	if errors.Is(e, sql.ErrNoRows) {
		response(w, 404, object{"_tag": "EnvironmentResourceNotFoundError", "code": "not_found", "reason": "thread_not_found", "traceId": traceID()})
		return
	}
	if e != nil {
		reason := "orchestration_thread_snapshot_failed"
		if view == "history" {
			reason = "orchestration_thread_history_failed"
		}
		if view == "bounded" {
			reason = "orchestration_thread_bounded_snapshot_failed"
		}
		response(w, 500, object{"_tag": "EnvironmentInternalError", "code": "internal_error", "reason": reason, "traceId": traceID()})
		return
	}
	response(w, 200, v)
}
func (s *Server) dispatch(cmd object) (object, error) {
	id, command, op := str(cmd, "threadId"), str(cmd, "commandId"), str(cmd, "type")
	if op == "thread.delete" || op == "thread.archive" || op == "thread.unarchive" {
		return s.dispatchThreadCascade(cmd)
	}
	if isProjectedThreadCommand(op) {
		return s.changeThreadSidebar(cmd)
	}
	if id != "" && op != "thread.create" {
		if err := s.ensureLegacyTranscript(id); err != nil {
			return nil, err
		}
	}
	if op == "runtime-request.respond" {
		return s.answer(cmd)
	}
	if op == "message.dispatch" {
		cmd["createdBy"] = "user"
		return s.beginTurn(cmd)
	}
	if id == "" || command == "" {
		return nil, errors.New("threadId and commandId are required")
	}
	if op == "thread.project.adopt-folder" {
		return nil, fmt.Errorf("unsupported orchestration command %q", op)
	}
	return s.commitThreadCommand(cmd)
}

func (s *Server) commitThreadCommand(cmd object) (object, error) {
	id := rawString(cmd, "threadId")
	tx, e := s.db.Begin()
	if e != nil {
		return nil, e
	}
	defer tx.Rollback()
	result, e := s.dispatchThreadTx(tx, cmd)
	if e != nil {
		return nil, e
	}
	if e = tx.Commit(); e != nil {
		return nil, e
	}
	s.notify("shell")
	s.notify("thread/" + id)
	return result, nil
}

func (s *Server) dispatchThreadTx(tx *sql.Tx, cmd object) (object, error) {
	id, command, op := str(cmd, "threadId"), str(cmd, "commandId"), str(cmd, "type")
	var receiptID, receiptOp string
	var seq int64
	e := tx.QueryRow("SELECT aggregate_id,command_type,result_sequence FROM orchestration_command_receipts WHERE command_id=?", command).Scan(&receiptID, &receiptOp, &seq)
	if e == nil {
		if receiptID != id || receiptOp != op {
			return nil, errors.New("command id already used")
		}
		return object{"sequence": seq}, nil
	}
	if !errors.Is(e, sql.ErrNoRows) {
		return nil, e
	}
	ts := now()
	t, e := threadRow(tx, id)
	var event string
	if op == "thread.create" {
		if e == nil {
			return nil, errors.New("thread already exists")
		}
		if !errors.Is(e, sql.ErrNoRows) {
			return nil, e
		}
		if cmd["initialMessage"] != nil || cmd["linkOrigin"] != nil || cmd["delegatedFrom"] != nil || cmd["workflowRun"] != nil || cmd["importedNativeThread"] != nil {
			return nil, errors.New("unsupported thread origin")
		}
		projectID := str(cmd, "projectId")
		var exists bool
		if e = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM projection_projects WHERE project_id=? AND deleted_at IS NULL)", projectID).Scan(&exists); e != nil || !exists {
			return nil, errors.New("project not found")
		}
		model, _ := cmd["modelSelection"].(map[string]any)
		instance := str(model, "instanceId")
		if instance == "" {
			instance = str(model, "provider")
		}
		if instance == "" || str(model, "model") == "" || str(cmd, "title") == "" {
			return nil, errors.New("title and model selection are required")
		}
		if !slices.Contains([]string{"approval-required", "auto-accept-edits", "auto", "full-access"}, str(cmd, "runtimeMode")) || !slices.Contains([]string{"default", "plan"}, str(cmd, "interactionMode")) {
			return nil, errors.New("invalid thread mode")
		}
		t = object{"id": id, "projectId": projectID, "title": str(cmd, "title"), "createdBy": cmd["createdBy"], "creationSource": cmd["creationSource"], "providerInstanceId": instance, "modelSelection": model, "runtimeMode": cmd["runtimeMode"], "interactionMode": cmd["interactionMode"], "branch": cmd["branch"], "worktreePath": cmd["worktreePath"], "pullRequests": []any{}, "activeProviderThreadId": nil, "lineage": object{"rootThreadId": id, "parentThreadId": nil, "relationshipToParent": nil}, "forkedFrom": nil, "createdAt": ts, "updatedAt": ts, "archivedAt": nil, "settledOverride": nil, "settledAt": nil, "snoozedUntil": nil, "snoozedAt": nil, "lastVisitedAt": nil, "deletedAt": nil}
		if origin, ok := cmd["_mcpLaunchOrigin"].(*mcpLaunchOrigin); ok {
			if origin.titleRenamed {
				t["titleRenamed"] = true
			}
			if origin.link != nil {
				t["linkOrigin"] = origin.link
				if origin.delegatedFrom != nil {
					t["delegatedFrom"] = origin.delegatedFrom
				}
				if origin.workflow != nil {
					t["workflowRun"] = origin.workflow
				}
			}
		}
		_, e = tx.Exec(`INSERT INTO orchestration_v2_projection_threads(thread_id,project_id,title,default_provider,runtime_mode,interaction_mode,created_at,updated_at,payload_json,provider_instance_id) VALUES(?,?,?,?,?,?,?,?,?,?)`, id, projectID, t["title"], instance, t["runtimeMode"], t["interactionMode"], ts, ts, jsonValue(t), instance)
		event = "thread.created"
	} else {
		if e != nil {
			return nil, e
		}
		if t["deletedAt"] != nil {
			return nil, errors.New("thread is deleted")
		}
		switch op {
		case "thread.project.adopt-folder":
			if err := adoptThreadFolder(tx, t, cmd); err != nil {
				return nil, err
			}
			event = "thread.metadata-updated"
		case "thread.metadata.update":
			for k := range cmd {
				if !slices.Contains([]string{"commandId", "threadId", "type", "title", "branch", "worktreePath", "expectedEmpty", "expectedWorktreePath"}, k) {
					return nil, fmt.Errorf("unsupported thread metadata field %q", k)
				}
			}
			if path, ok := cmd["expectedWorktreePath"]; ok && path != t["worktreePath"] {
				return nil, fmt.Errorf("Thread %s worktree changed before the metadata update could be applied.", id)
			}
			if cmd["expectedEmpty"] == true {
				var busy bool
				if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_messages WHERE thread_id=?1) OR EXISTS(SELECT 1 FROM orchestration_v2_projection_runs WHERE thread_id=?1)", id).Scan(&busy); err != nil {
					return nil, err
				}
				if busy || t["archivedAt"] != nil {
					return nil, errors.New("Only an empty active thread in the target project can change workspace during launch.")
				}
			}
			if _, ok := cmd["title"]; ok {
				if str(cmd, "title") == "" {
					return nil, errors.New("empty title")
				}
				t["title"] = str(cmd, "title")
				t["titleRenamed"] = true
			}
			for _, key := range []string{"branch", "worktreePath"} {
				if v, ok := cmd[key]; ok {
					t[key] = v
				}
			}
			event = "thread.metadata-updated"
		default:
			return nil, fmt.Errorf("unsupported orchestration command %q", op)
		}
		t["updatedAt"] = ts
		_, e = tx.Exec("UPDATE orchestration_v2_projection_threads SET project_id=?,title=?,archived_at=?,updated_at=?,payload_json=? WHERE thread_id=?", t["projectId"], t["title"], t["archivedAt"], ts, jsonValue(t), id)
	}
	if e != nil {
		return nil, e
	}
	seq, e = appendCommandEvent(tx, id, command, event, ts, t["providerInstanceId"], t)
	if e != nil {
		return nil, e
	}
	_, e = tx.Exec("INSERT INTO orchestration_command_receipts(command_id,aggregate_kind,aggregate_id,accepted_at,result_sequence,status,command_type) VALUES(?,'thread',?,?,?,'accepted',?)", command, id, ts, seq, op)
	if e != nil {
		return nil, e
	}
	e = advanceThreadProjection(tx, seq, ts)
	if e != nil {
		return nil, e
	}
	return object{"sequence": seq}, nil
}

func appendCommandEvent(tx *sql.Tx, id, command, event, ts string, provider any, payload object) (int64, error) {
	return appendCommandEventMeta(tx, id, command, event, ts, object{"providerInstanceId": provider}, payload)
}

func appendCommandEventMeta(tx *sql.Tx, id, command, event, ts string, meta, payload object) (int64, error) {
	return appendScopedCommandEvent(tx, id, id, command, event, ts, meta, payload)
}
func appendScopedCommandEvent(tx *sql.Tx, id, allocator, command, event, ts string, meta, payload object) (int64, error) {
	return threadEventRow(tx, scopedEventID(allocator, command), id, command, event, ts, payload, meta)
}

func scopedEventID(allocator, command string) string {
	return "event:thread:" + launchIDPart(allocator) + ":command:" + launchIDPart(command) + ":" + uuid.NewString()
}
