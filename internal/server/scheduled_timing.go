package server

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"t3go/internal/workflows"
)

func (s *Server) scheduledModeDenial(mode string, thread any) string {
	if thread != nil {
		return ""
	}
	return s.policy.modeRefusal(mode, false)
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

func (s *Server) setScheduledTaskEnabled(ctx context.Context, id string, enabled, canRunShell bool) (object, error) {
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
		if task["gateScript"] != nil {
			if reason := s.gateDenial(canRunShell); reason != "" {
				return nil, scheduledTaskError(id, reason, nil)
			}
		}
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
	err = s.db.QueryRowContext(ctx, "UPDATE scheduled_tasks SET enabled=?,next_run_at=?,updated_at=? WHERE task_id=? AND gate_script IS ? RETURNING task_id", enabled, next, ts, id, task["gateScript"]).Scan(&updated)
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
