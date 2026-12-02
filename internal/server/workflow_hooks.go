package server

import (
	"context"
	"strings"

	"github.com/google/uuid"
)

func workflowHookID(workflow, name string) string {
	part := func(v string) string { return strings.ReplaceAll(githubURIComponent(v), ".", "%2E") }
	return "wf-" + part(workflow) + "." + part(name)
}

func (s *Server) workflowHooks(ctx context.Context) (object, error) {
	w := &s.workflows
	w.mu.Lock()
	defer w.mu.Unlock()
	f := s.currentWorkflowFiles()
	if f == nil {
		return nil, workflowError(workflowsOff)
	}
	hooks := []object{}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	for _, summary := range f.good.summaries() {
		for _, label := range summary.Triggers {
			name, ok := strings.CutPrefix(label, "webhook ")
			if !ok {
				continue
			}
			id := workflowHookID(summary.Name, name)
			if _, err := tx.ExecContext(ctx, "INSERT INTO workflow_hooks(hook_id,token) VALUES(?,?) ON CONFLICT DO NOTHING", id, uuid.NewString()); err != nil {
				return nil, err
			}
			var token string
			if err := tx.QueryRowContext(ctx, "SELECT token FROM workflow_hooks WHERE hook_id=?", id).Scan(&token); err != nil {
				return nil, err
			}
			hooks = append(hooks, object{"workflow": summary.Name, "name": name, "path": "/api/hooks/" + githubURIComponent(id) + "/" + token})
		}
	}
	return object{"hooks": hooks}, tx.Commit()
}
