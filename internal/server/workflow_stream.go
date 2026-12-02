package server

import (
	"context"
	"database/sql"
	"maps"
	"reflect"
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

type workflowWake struct {
	catalog, runs <-chan struct{}
}

func (s *Server) workflowSnapshot(ctx context.Context) (object, workflowWake, error) {
	w := &s.workflows
	w.mu.Lock()
	f := s.currentWorkflowFiles()
	wake := workflowWake{w.changed, w.runsChanged}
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
	var previous object
	var lastCounts workflowCounts
	var lastCatalog <-chan struct{}
	for ctx.Err() == nil {
		var frame any
		var wake workflowWake
		send := true
		var err error
		if f.Tag == "workflows.counts" {
			var counts workflowCounts
			counts, wake, err = c.workflowCounts(ctx)
			send = lastCatalog != wake.catalog || counts != lastCounts
			lastCounts = counts
			frame = counts
		} else {
			var next object
			next, wake, err = c.workflowSnapshot(ctx)
			frame = next
			if err == nil && f.Payload["changes"] == true && previous != nil && lastCatalog == wake.catalog {
				frame = workflowDelta(previous, next)
			}
			previous = next
		}
		if err != nil {
			if ctx.Err() == nil {
				c.fail(f.ID, object{"_tag": "Die", "defect": err.Error()})
			}
			return
		}
		lastCatalog = wake.catalog
		if send {
			if c.write(object{"_tag": "Chunk", "requestId": f.ID, "values": []any{frame}}) != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-acks:
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-wake.catalog:
		case <-wake.runs:
		}
	}
}

func workflowDelta(before, after object) object {
	change := object{"_tag": "changed", "removed": []string{}, "closed": []object{}}
	for _, field := range []string{"runs", "questions"} {
		key := func(r object) [2]string { return [2]string{rawString(r, "runId"), rawString(r, "name")} }
		prev := make(map[[2]string]object)
		for _, r := range before[field].([]object) {
			prev[key(r)] = r
		}
		diff := []object{}
		for _, r := range after[field].([]object) {
			k := key(r)
			if !reflect.DeepEqual(prev[k], r) {
				diff = append(diff, r)
			}
			delete(prev, k)
		}
		change[field] = diff
		for _, r := range before[field].([]object) {
			k := key(r)
			if _, ok := prev[k]; !ok {
				continue
			}
			if field == "runs" {
				change["removed"] = append(change["removed"].([]string), k[0])
			} else {
				change["closed"] = append(change["closed"].([]object), object{"runId": k[0], "name": k[1]})
			}
		}
	}
	return change
}

const workflowRecentFilter = ` WHERE run_id IN (
		SELECT * FROM (SELECT run_id FROM workflow_runs WHERE NOT(status='skipped' AND parent_run_id IS NULL)
			ORDER BY started_at DESC,rowid DESC LIMIT 500)
		UNION ALL SELECT * FROM (SELECT run_id FROM workflow_runs WHERE status='skipped' AND parent_run_id IS NULL
			ORDER BY started_at DESC,rowid DESC LIMIT 500)
		UNION ALL SELECT run_id FROM workflow_runs WHERE status='paused'
		UNION ALL SELECT run_id FROM workflow_waits WHERE request_json IS NOT NULL AND signalled_at IS NULL)
		ORDER BY started_at DESC,run_id`
