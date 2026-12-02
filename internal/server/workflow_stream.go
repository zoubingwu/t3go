package server

import (
	"context"
	"database/sql"
	"maps"
	"slices"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"

	"t3go/internal/workflows"
)

func (files definitionSet) summaries() []workflows.Summary {
	names := slices.Collect(maps.Keys(files))
	collate.New(language.English).SortStrings(names)
	indices := map[string]int{}
	latest := []workflows.Summary{}
	for _, name := range names {
		for _, d := range files[name] {
			summary := d.Summary
			if i, ok := indices[summary.Name]; ok {
				if summary.Version > latest[i].Version {
					latest[i] = summary
				}
			} else {
				indices[summary.Name] = len(latest)
				latest = append(latest, summary)
			}
		}
	}
	return latest
}

func (s *Server) workflowSnapshot(ctx context.Context) (object, <-chan struct{}, error) {
	w := &s.workflows
	w.mu.Lock()
	f := s.currentWorkflowFiles()
	wake := w.changed
	snapshot := object{"workflows": []workflows.Summary{}, "runs": []object{}, "questions": []object{}}
	if f == nil {
		w.mu.Unlock()
		return snapshot, wake, nil
	}
	snapshot["definition"] = object{"revision": f.revision, "problem": f.summary}
	if !f.engineLoaded {
		w.mu.Unlock()
		return snapshot, wake, nil
	}
	good := f.good // Reconciliation publishes a new map for each revision.
	w.mu.Unlock()
	snapshot["workflows"] = good.summaries()
	defs := good.byTag()
	tx, err := s.exportReaders.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, wake, err
	}
	defer tx.Rollback()
	runs, err := objects(tx, workflowRunSelect+workflowRecentFilter)
	if err != nil {
		return nil, wake, err
	}
	for _, r := range runs {
		projectWorkflowRun(r, defs)
	}
	snapshot["runs"] = runs
	snapshot["questions"], err = workflowQuestions(tx, "")
	if err != nil {
		return nil, wake, err
	}
	return snapshot, wake, tx.Commit()
}

func (c *socket) streamWorkflows(ctx context.Context, f rpcFrame, acks <-chan struct{}) {
	if !c.allowed(f.ID, "orchestration:read") {
		return
	}
	for ctx.Err() == nil {
		var frame any
		var wake <-chan struct{}
		var err error
		if f.Tag == "workflows.counts" {
			frame, wake, err = c.workflowCounts(ctx)
		} else {
			frame, wake, err = c.workflowSnapshot(ctx)
		}
		if err != nil {
			if ctx.Err() == nil {
				c.fail(f.ID, object{"_tag": "Die", "defect": err.Error()})
			}
			return
		}
		if c.write(object{"_tag": "Chunk", "requestId": f.ID, "values": []any{frame}}) != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-acks:
		}
		select {
		case <-ctx.Done():
			return
		case <-wake:
		}
	}
}

const workflowRecentFilter = ` WHERE run_id IN (
		SELECT * FROM (SELECT run_id FROM workflow_runs WHERE NOT(status='skipped' AND parent_run_id IS NULL)
			ORDER BY started_at DESC,rowid DESC LIMIT 500)
		UNION ALL SELECT * FROM (SELECT run_id FROM workflow_runs WHERE status='skipped' AND parent_run_id IS NULL
			ORDER BY started_at DESC,rowid DESC LIMIT 500)
		UNION ALL SELECT run_id FROM workflow_runs WHERE status='paused'
		UNION ALL SELECT run_id FROM workflow_waits WHERE request_json IS NOT NULL AND signalled_at IS NULL)
		ORDER BY started_at DESC,run_id`
