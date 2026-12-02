package server

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"t3go/internal/workflows"
)

func (s *Server) scheduledModeDenial(mode string, thread any) string {
	if s.policy == nil || thread != nil {
		return ""
	}
	ceiling := rawString(asObject(s.policy.data["limits"]), "maxRuntimeMode")
	if ceiling == "" || slices.Index(mcpRuntimeModes, mode) <= slices.Index(mcpRuntimeModes, ceiling) {
		return ""
	}
	labels := map[string]string{"approval-required": "Supervised", "auto-accept-edits": "Auto-accept edits", "auto": "Auto", "full-access": "Full access"}
	return rawString(s.policy.data, "organization") + " limits threads to " + labels[ceiling] + "."
}

func nextScheduledTaskTime(schedule object, at time.Time) *string {
	var next time.Time
	switch rawString(schedule, "type") {
	case "once":
		ms, ok := legacyTime(rawString(schedule, "runAt"))
		if !ok || ms <= at.UnixMilli() {
			return nil
		}
		next = time.UnixMilli(ms)
	case "interval", "fixed_time":
		clock := workflows.Schedule{Type: rawString(schedule, "type"), TimeOfDay: rawString(schedule, "timeOfDay")}
		clock.EveryMS, _ = schedule["everyMs"].(float64)
		for _, d := range arrayField(schedule, "weekdays") {
			clock.Weekdays = append(clock.Weekdays, int(d.(float64)))
		}
		next = nextWorkflowSchedule(&clock, at)
		if next.IsZero() || next.UnixMilli() > 8640000000000000 {
			return nil
		}
	default:
		return nil
	}
	value := iso(next)
	return &value
}

func (s *Server) setScheduledTaskEnabled(ctx context.Context, id string, enabled bool) (object, error) {
	task, err := s.scheduledTask(ctx, id)
	if err != nil {
		return nil, err
	}
	if task["enabled"] == enabled {
		return object{"task": task}, nil
	}
	at := time.Now()
	var next *string
	if enabled {
		if reason := rawString(task, "blockedByPolicy"); reason != "" {
			return nil, scheduledTaskError(id, reason, nil)
		}
		if reason := s.scheduledModeDenial(rawString(task, "runtimeMode"), task["threadId"]); reason != "" {
			return nil, scheduledTaskError(id, reason, nil)
		}
		schedule := asObject(task["schedule"])
		next = nextScheduledTaskTime(schedule, at)
		if next == nil && schedule["type"] == "once" {
			return nil, scheduledTaskError(id, "The run time has passed. Pick a time in the future.", nil)
		}
	}
	ts := iso(at)
	var updated string
	err = s.db.QueryRowContext(ctx, "UPDATE scheduled_tasks SET enabled=?,next_run_at=?,updated_at=? WHERE task_id=? RETURNING task_id", enabled, next, ts, id).Scan(&updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, scheduledTaskError(id, "Schedule task not found.", nil)
	}
	if err != nil {
		return nil, scheduledTaskError(id, "Could not update schedule task.", sqliteFailure(err))
	}
	s.notify("scheduledTasks")
	task["enabled"], task["nextRunAt"], task["updatedAt"] = enabled, next, ts
	return object{"task": task}, nil
}
