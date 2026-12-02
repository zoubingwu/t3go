package server

import "context"

type workflowCounts struct {
	NeedsYou int64 `json:"needsYou"`
	Active   int64 `json:"active"`
	Total    int64 `json:"total"`
}

func (s *Server) workflowCounts(ctx context.Context) (workflowCounts, workflowWake, error) {
	w := &s.workflows
	w.mu.Lock()
	defer w.mu.Unlock()
	var counts workflowCounts
	f := s.currentWorkflowFiles()
	wake := workflowWake{w.changed, w.runsChanged}
	if f == nil || !f.engineLoaded {
		return counts, wake, nil
	}
	err := s.exportReaders.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM workflow_waits WHERE request_json IS NOT NULL AND signalled_at IS NULL)
			+ (SELECT count(*) FROM workflow_runs WHERE status='paused'),
		(SELECT count(*) FROM workflow_runs WHERE ended_at IS NULL),
		(SELECT count(*) FROM workflow_runs)`).Scan(&counts.NeedsYou, &counts.Active, &counts.Total)
	return counts, wake, err
}
