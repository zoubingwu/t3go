package server

import "context"

type workflowCounts struct {
	NeedsYou int64 `json:"needsYou"`
	Active   int64 `json:"active"`
	Total    int64 `json:"total"`
}

func (s *Server) workflowCounts(ctx context.Context) (workflowCounts, <-chan struct{}, error) {
	w := &s.workflows
	w.mu.Lock()
	defer w.mu.Unlock()
	var counts workflowCounts
	f := s.currentWorkflowFiles()
	if f == nil || !f.engineLoaded {
		return counts, w.changed, nil
	}
	err := s.exportReaders.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM workflow_waits WHERE request_json IS NOT NULL AND signalled_at IS NULL)
			+ (SELECT count(*) FROM workflow_runs WHERE status='paused'),
		(SELECT count(*) FROM workflow_runs WHERE ended_at IS NULL),
		(SELECT count(*) FROM workflow_runs)`).Scan(&counts.NeedsYou, &counts.Active, &counts.Total)
	return counts, w.changed, err
}

func (c *socket) streamWorkflowCounts(ctx context.Context, f rpcFrame, acks <-chan struct{}) {
	if !c.allowed(f.ID, "orchestration:read") {
		return
	}
	for ctx.Err() == nil {
		counts, wake, err := c.workflowCounts(ctx)
		if err != nil {
			if ctx.Err() == nil {
				c.fail(f.ID, object{"_tag": "Die", "defect": err.Error()})
			}
			return
		}
		if c.write(object{"_tag": "Chunk", "requestId": f.ID, "values": []workflowCounts{counts}}) != nil {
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
