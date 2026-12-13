package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"t3go/internal/workflows"
)

func workflowError(message string) error {
	return &rpcFailure{object{"_tag": "WorkflowRequestError", "message": message}}
}

func (s *Server) workflowQueryDefinitions() (map[string]workflows.Definition, bool, error) {
	w := &s.workflows
	w.mu.Lock()
	defer w.mu.Unlock()
	f := s.currentWorkflowFiles()
	if f == nil {
		return nil, false, workflowError(workflowsOff)
	}
	return f.good.byTag(), f.engineLoaded, nil
}

func (s *Server) workflowRun(ctx context.Context, id string) (object, error) {
	defs, loaded, err := s.workflowQueryDefinitions()
	if err != nil {
		return nil, err
	}
	missing := workflowError("Workflow run " + id + " was not found.")
	if !loaded {
		return nil, missing
	}
	tx, err := s.exportReaders.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	runs, err := objects(tx, workflowRunSelect+" WHERE run_id=?", id)
	if err != nil {
		return nil, err
	}
	if len(runs) == 0 {
		return nil, missing
	}
	run := runs[0]
	projectWorkflowRun(run, defs)
	steps, err := objects(tx, workflowStepsSelect, id)
	if err != nil {
		return nil, err
	}
	for _, step := range steps {
		preserveWorkflowJSON(step, "result")
		if step["ahead"] == nil {
			delete(step, "ahead")
		}
	}
	refs, err := objects(tx, `SELECT json_object('kind',kind,'key',key,'address',json(address_json),
		'title',title,'url',url,'state',state,'steps',json(steps_json),'origin',origin)
		FROM workflow_run_references WHERE run_id=? ORDER BY rowid`, id)
	if err != nil {
		return nil, err
	}
	questions, err := workflowQuestions(tx, "AND w.run_id=?", id)
	if err != nil {
		return nil, err
	}
	return object{"run": run, "steps": steps, "references": refs, "questions": questions}, tx.Commit()
}

const workflowRunSelect = `SELECT json_object('runId',run_id,'workflow',workflow,'version',version,
	'title',title,'status',status,'detail',detail,'result',result_json,'pauses',pauses,
	'parentRunId',parent_run_id,'parentStep',parent_wait,'tags',json(nullif(tags_json,'[]')),
	'subject',json(subject_json),'startedAt',started_at,'updatedAt',updated_at,'endedAt',ended_at,
	'engineTag',engine_tag,'held',held) FROM workflow_runs`

// Workflow payloads are also printed by the CLI. Carry the original JSON field order through.
func preserveWorkflowJSON(row object, key string) {
	if raw, ok := row[key].(string); ok {
		row[key] = json.RawMessage(raw)
	}
}

func projectWorkflowRun(run object, defs map[string]workflows.Definition) {
	preserveWorkflowJSON(run, "result")
	d, found := defs[rawString(run, "engineTag")]
	delete(run, "engineTag")
	held := findInteger(run, "held") == 1
	delete(run, "held")
	for _, key := range []string{"tags", "subject"} {
		if run[key] == nil {
			delete(run, key)
		}
	}
	run["retired"] = run["endedAt"] == nil && !found
	run["resumesAt"] = nil
	i := findInteger(run, "pauses") - 1
	if run["status"] == "paused" && !held && i >= 0 && i < len(d.ResumeAfter) && d.ResumeAfter[i] != nil {
		if ms, ok := legacyTime(rawString(run, "updatedAt")); ok {
			run["resumesAt"] = iso(time.UnixMilli(ms + int64(*d.ResumeAfter[i])))
		}
	}
}

const workflowStepsSelect = `SELECT json_object('name',s.name,'kind',s.kind,'status',iif(back.seq IS NULL,s.status,'running'),
	'attempts',s.attempts,'detail',s.detail,'threadId',s.thread_id,'environmentId',s.environment_id,
	'result',s.result_json,'said',s.said,'startedAt',s.started_at,'endedAt',iif(back.seq IS NULL,s.ended_at,NULL),
	'ahead',CASE WHEN s.kind='queue' AND (s.status='running' OR back.seq IS NOT NULL) THEN (
		SELECT count(*) FROM workflow_pool_places me JOIN workflow_pool_places other
		ON other.pool=me.pool AND other.run_id!=me.run_id AND (
			(other.state='returning' AND (me.state='queued' OR other.seq<me.seq)) OR
			(other.state='queued' AND me.state='queued' AND other.seq<me.seq))
		WHERE me.run_id=s.run_id AND me.name=s.name) END)
	FROM workflow_steps s LEFT JOIN workflow_pool_places back ON s.kind='queue' AND back.run_id=s.run_id
		AND back.name=s.name AND back.state='returning'
	WHERE s.run_id=? ORDER BY s.started_at,s.rowid`
