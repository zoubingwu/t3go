package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

type childBatch struct {
	task, prompt string
	title        any
}
type nativeChildQuery struct {
	instance, session string
	batch             childBatch
	siblings          []childBatch
}
type nativeChild struct {
	id, role, prompt string
	logURI           *string
}

func (s *Server) nativeChildWork(ctx context.Context, id string) (object, error) {
	result := object{"children": []object{}}
	fail := func(cause object) error {
		return &rpcFailure{object{"_tag": "OrchestrationV2GetNativeChildWorkError", "threadId": id, "cause": cause}}
	}
	hydrate := func(threadID string) error {
		if err := s.ensureLegacyTranscript(threadID); err != nil {
			return fail(threadProjectionCause(threadID, legacyTranscriptCause(threadID, err)))
		}
		return nil
	}
	if err := hydrate(id); err != nil {
		return nil, err
	}
	thread, err := childWorkThread(s.exportReaders, id)
	if err != nil {
		return nil, fail(nativeProjectionCause(id, err))
	}
	lineage, fork := asObject(thread["lineage"]), asObject(thread["forkedFrom"])
	parent := rawString(lineage, "parentThreadId")
	if parent == "" || thread["creationSource"] != "provider" || lineage["relationshipToParent"] != "subagent" || fork["type"] != "node" {
		return result, nil
	}
	if err := hydrate(parent); err != nil {
		return nil, err
	}
	tx, err := s.exportReaders.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	q, err := lookupNativeChildBatch(tx, parent, rawString(thread, "id"), fork["nodeId"])
	if err != nil {
		return nil, fail(nativeProjectionCause(parent, err))
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	if q == nil || !nativeChildID.MatchString(q.session) {
		return result, nil
	}
	profile := filepath.Join(s.dir, "providers", "antigravity", fmt.Sprintf("%x", sha256.Sum256([]byte(q.instance))))
	canonical, err := filepath.EvalSymlinks(profile)
	if err != nil {
		return result, nil
	}
	root, err := os.OpenRoot(canonical)
	if err != nil {
		return result, nil
	}
	defer root.Close()
	children := detachedChildren(root, q)
	if len(children) == 0 {
		children, err = storedNativeChildren(ctx, root, q)
		if err != nil {
			return nil, fail(namedCause("AntigravityChildWorkReadError", "Could not read Antigravity subagent records.", nativeDatabaseCause(err)))
		}
	}
	entries := make([]object, 0, len(children))
	budget := min(256<<10, (512<<10)/max(1, len(children)))
	for _, child := range children {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		steps, truncated := child.transcript(root, budget)
		entries = append(entries, object{"conversationId": child.id, "role": child.role, "prompt": child.prompt, "steps": steps, "truncated": truncated})
	}
	result["children"] = entries
	return result, nil
}

func nativeProjectionCause(owner string, err error) object {
	var schema *projectionSchemaError
	if errors.As(err, &schema) {
		return projectionSchemaCause(owner, schema.detail(), schema.schema != "OrchestrationV2AppThreadJson")
	}
	return threadReadFailureCause(owner, err)
}

func childWorkThread(tx queryer, id string) (object, error) {
	rows, err := storedObjects(tx, "OrchestrationV2AppThreadJson", "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id=?", id)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, sql.ErrNoRows
	}
	return rows[0], nil
}

func lookupNativeChildBatch(tx *sql.Tx, parent, id string, nodeID any) (*nativeChildQuery, error) {
	if _, err := childWorkThread(tx, parent); err != nil {
		return nil, err
	}
	tasks, err := storedObjects(tx, "OrchestrationV2SubagentJson", "SELECT payload_json FROM orchestration_v2_projection_subagents WHERE thread_id=? ORDER BY coalesce(started_at,''),subagent_id", parent)
	if err != nil {
		return nil, err
	}
	task := recordWithField(tasks, "id", nodeID)
	uid := rawString(asObject(task["nativeTaskRef"]), "nativeId")
	if task["childThreadId"] != id || task["driver"] != "antigravity" || task["origin"] != "provider_native" || task["runId"] == nil || uid == "" {
		return nil, nil
	}
	var cohort []object
	for _, row := range tasks {
		if row["origin"] == "provider_native" && row["driver"] == "antigravity" && row["providerInstanceId"] == task["providerInstanceId"] {
			cohort = append(cohort, row)
		}
	}
	runs, err := storedObjects(tx, "OrchestrationV2RunJson", "SELECT payload_json FROM orchestration_v2_projection_runs WHERE thread_id=? AND run_id IN (SELECT value FROM json_each(?)) ORDER BY ordinal", parent, jsonValue(cohortIDs(cohort, "runId")))
	if err != nil {
		return nil, err
	}
	providers, err := storedObjects(tx, "OrchestrationV2ProviderThreadJson", "SELECT payload_json FROM orchestration_v2_projection_provider_threads WHERE thread_id=? ORDER BY provider_thread_id", parent)
	if err != nil {
		return nil, err
	}
	attempts, err := storedObjects(tx, "OrchestrationV2RunAttemptJson", "SELECT payload_json FROM orchestration_v2_projection_run_attempts WHERE thread_id=? AND attempt_id IN (SELECT value FROM json_each(?)) ORDER BY attempt_ordinal", parent, jsonValue(cohortIDs(runs, "activeAttemptId")))
	if err != nil {
		return nil, err
	}
	byRun, byProvider, byAttempt := indexRecords(runs, "id"), indexRecords(providers, "id"), indexRecords(attempts, "id")
	sessionOf := func(row object) string {
		run := byRun[rawString(row, "runId")]
		a := byAttempt[rawString(run, "activeAttemptId")]
		if session, ok := a["nativeThreadId"].(string); ok {
			return session
		}
		return rawString(asObject(byProvider[rawString(run, "providerThreadId")]["nativeThreadRef"]), "nativeId")
	}
	q := &nativeChildQuery{instance: rawString(task, "providerInstanceId"), session: sessionOf(task), batch: childBatch{uid, rawString(task, "prompt"), task["title"]}}
	if q.session == "" || byProvider[rawString(byRun[rawString(task, "runId")], "providerThreadId")]["providerInstanceId"] != q.instance {
		return nil, nil
	}
	for _, other := range cohort {
		native := rawString(asObject(other["nativeTaskRef"]), "nativeId")
		if other["id"] != task["id"] && native != "" && sessionOf(other) == q.session {
			q.siblings = append(q.siblings, childBatch{native, rawString(other, "prompt"), other["title"]})
		}
	}
	return q, nil
}
