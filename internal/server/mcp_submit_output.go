package server

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"sync"

	"github.com/google/uuid"
)

//go:embed mcp_submit_output_tool.json
var submitOutputSchemaJSON []byte
var submitOutputToolSchema = sync.OnceValue(func() object {
	var tool object
	if err := json.Unmarshal(submitOutputSchemaJSON, &tool); err != nil {
		panic(err)
	}
	return tool
})

func (s *Server) mcpSubmitOutput(ctx context.Context, caller mcpCaller, text string) object {
	parent, refusal := s.mcpActiveCaller(ctx, caller, true)
	if refusal != nil {
		return mcpQueueError(refusal)
	}
	failed := func() object { return mcpToolFailure("orchestration_error", "The operation could not be completed.") }
	run, err := s.requestedOutputRun(ctx, caller.thread, rawString(parent, "activeRunId"))
	if err != nil {
		return failed()
	}
	if run == nil {
		return mcpToolFailure("invalid_request", "This turn was not asked for a result. Reply in your message instead.")
	}
	value, problem := checkRunOutput(asObject(run["outputSchema"]), text)
	if problem != "" {
		return mcpToolFailure("invalid_request", problem)
	}
	if err := s.recordRunOutput(ctx, caller.thread, run, value); err != nil {
		return failed()
	}
	return mcpToolResult(jsJSON(object{"runId": run["id"]}))
}

// A resumed agent can still owe the most recent result in its current conversation.
func (s *Server) requestedOutputRun(ctx context.Context, thread, active string) (object, error) {
	if active == "" {
		return nil, nil
	}
	tx, err := s.exportReaders.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	asked, err := objects(tx, `SELECT payload_json FROM orchestration_v2_projection_runs WHERE thread_id=? AND json_type(payload_json,'$.outputSchema')='object'
    AND status!='queued' AND NOT(status='cancelled' AND json_extract(payload_json,'$.startedAt') IS NULL AND json_extract(payload_json,'$.restartContinuationOfRunId') IS NULL)
    ORDER BY run_id=? DESC,ordinal DESC LIMIT 1`, thread, active)
	if err != nil || len(asked) == 0 {
		return nil, err
	}
	run := asked[0]
	if run["id"] == active {
		return run, nil
	}
	if run["status"] != "completed" || run["output"] != nil {
		return nil, nil
	}
	boundary, err := handoffBoundary(tx, thread)
	if err != nil || run["ordinal"].(float64) < float64(boundary) {
		return nil, err
	}
	return run, nil
}

func (s *Server) recordRunOutput(ctx context.Context, thread string, run object, value any) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var allowed bool
	err = tx.QueryRowContext(ctx, `SELECT (status IN ('preparing','starting','running','waiting') OR (status='completed' AND json_extract(payload_json,'$.output') IS NULL)) AND NOT EXISTS(
    SELECT 1 FROM orchestration_v2_projection_turn_items WHERE thread_id=?1 AND run_id=?2 AND type='run_interrupt_request')
    FROM orchestration_v2_projection_runs WHERE thread_id=?1 AND run_id=?2`, thread, run["id"]).Scan(&allowed)
	if err != nil {
		return err
	}
	if !allowed {
		return errors.New("run no longer accepts output")
	}
	ts := now()
	c := sidebarCommand{thread: thread, id: "mcp:" + uuid.NewString(), op: "run.output.submit"}
	payload := object{"runId": run["id"], "output": object{"value": value, "submittedAt": ts}}
	change := threadChange{"run.output-submitted", ts, payload, changeMeta(run["id"], run["rootNodeId"], run["providerInstanceId"], nil), nil}
	if _, err := c.commitChanges(tx, []threadChange{change}, ts, 0); err != nil {
		return err
	}
	s.signalStream("thread/"+thread, false)
	s.signalStream("shell", false)
	return nil
}
