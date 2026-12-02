package server

import (
	"context"
	"database/sql"
	"slices"
	"strings"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

func workflowSubjectKey(input object) (kind, key string) {
	if issue := asObject(input["issue"]); issue != nil {
		return "issue", jsJSON([]string{rawString(issue, "tracker"), rawString(issue, "host"), cases.Lower(language.Und).String(rawString(issue, "scope")), rawString(issue, "key")})
	}
	if pr := asObject(input["pullRequest"]); pr != nil {
		k := storedPullKey(pr)
		if parsed, ok := parseLinkedPullURL(rawString(input, "subject")); ok && parsed.key.repository == k.repository && parsed.key.number == k.number {
			k = parsed.key
		}
		return "pullRequest", jsJSON([]any{k.host, k.repository, k.number})
	}
	return "", ""
}

func (s *Server) workflowRunsAbout(ctx context.Context, input object) (object, error) {
	defs, loaded, err := s.workflowQueryDefinitions()
	if err != nil {
		return nil, err
	}
	if !loaded {
		return object{"runs": []object{}, "questions": []object{}}, nil
	}
	tx, err := s.exportReaders.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	const recent = " ORDER BY started_at DESC,rowid DESC LIMIT 500"
	subject := rawString(input, "subject")
	runs, err := objects(tx, workflowRunSelect+" WHERE subject_url=? OR subject_key=?"+recent, subject, subject)
	if err != nil {
		return nil, err
	}
	if kind, key := workflowSubjectKey(input); kind != "" {
		matched, err := objects(tx, workflowRunSelect+" WHERE subject_kind=? AND subject_key=?"+recent, kind, key)
		if err != nil {
			return nil, err
		}
		have := make(map[string]bool, len(runs))
		for _, r := range runs {
			have[rawString(r, "runId")] = true
		}
		for _, r := range matched {
			if !have[rawString(r, "runId")] {
				runs = append(runs, r)
			}
		}
		slices.SortStableFunc(runs, func(a, b object) int { return strings.Compare(rawString(b, "startedAt"), rawString(a, "startedAt")) })
		runs = runs[:min(500, len(runs))]
	}
	ids := make([]string, 0, len(runs))
	for _, r := range runs {
		projectWorkflowRun(r, defs)
		ids = append(ids, rawString(r, "runId"))
	}
	questions, err := workflowQuestions(tx, "AND w.run_id IN (SELECT value FROM json_each(?))", jsonValue(ids))
	if err != nil {
		return nil, err
	}
	return object{"runs": runs, "questions": questions}, tx.Commit()
}

func workflowQuestions(tx *sql.Tx, filter string, args ...any) ([]object, error) {
	questions, err := objects(tx, `SELECT json_object('runId',w.run_id,'name',w.name,'askedAt',w.opened_at,
		'request',w.request_json,'kind',iif(json_type(w.request_json,'$.kind')='text',json_extract(w.request_json,'$.kind'),NULL),'thread',json((SELECT json_object('threadId',s.thread_id,'environmentId',s.environment_id)
			FROM workflow_steps s WHERE s.run_id=w.run_id AND s.thread_id IS NOT NULL ORDER BY s.started_at DESC,s.rowid DESC LIMIT 1)))
		FROM workflow_waits w WHERE w.request_json IS NOT NULL AND w.signalled_at IS NULL `+filter+" ORDER BY w.opened_at,w.rowid", args...)
	if err != nil {
		return nil, err
	}
	for _, q := range questions {
		preserveWorkflowJSON(q, "request")
		if q["kind"] == nil {
			delete(q, "kind")
		}
	}
	return questions, nil
}
