package server

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"t3go/internal/workflows"
)

func (w *workflowCatalog) checkTriggers() {
	select {
	case w.triggerChanges <- struct{}{}:
	default:
	}
}

// Run one sweep at a time. Definition reads and workflow starts can both need the catalog lock.
func (s *Server) watchWorkflowTriggers() {
	w := &s.workflows
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-w.triggerChanges:
		}
		w.mu.Lock()
		var good definitionSet
		var opened *workflowOpenedState
		if w.active != nil && w.active.engineLoaded {
			good = w.active.good
			opened = w.active.opened
		}
		w.mu.Unlock()
		if good != nil {
			if err := s.recoverWorkflowChildren(s.ctx, good.byTag()); err != nil && s.ctx.Err() == nil {
				fmt.Fprintln(os.Stderr, "recover workflow children:", err)
			}
			if err := s.sweepWorkflowTriggers(s.ctx, good, opened); err != nil && s.ctx.Err() == nil {
				fmt.Fprintln(os.Stderr, "workflow triggers:", err)
			}
		}
	}
}

type workflowSchedule struct {
	workflow, id, due string
	schedule          *workflows.Schedule
}

func (s *Server) sweepWorkflowTriggers(ctx context.Context, good definitionSet, opened *workflowOpenedState) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, "SELECT trigger_id,next_at FROM workflow_triggers ORDER BY trigger_id")
	if err != nil {
		return err
	}
	var saved []string
	dues := map[string]string{}
	for rows.Next() {
		var id, due string
		if err = rows.Scan(&id, &due); err != nil {
			rows.Close()
			return err
		}
		saved = append(saved, id)
		dues[id] = due
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	defs := good.byTag()
	var schedules []workflowSchedule
	var openings []workflowOpenedTrigger
	keep := map[string]bool{}
	for _, summary := range good.summaries() {
		prefix := summary.Name + "/"
		d := defs[summary.Name+"@"+jsJSON(summary.Version)]
		for _, t := range d.Triggers {
			id := prefix + t.ID
			if _, exists := dues[id]; !exists && t.Schedule != nil && strings.HasPrefix(t.ID, "daily:") {
				for _, prior := range saved {
					if suffix, ok := strings.CutPrefix(prior, prefix); ok && canonicalDailyID(suffix) == t.ID {
						id = prior
						break
					}
				}
			}
			keep[id] = true
			if t.Schedule != nil {
				schedules = append(schedules, workflowSchedule{summary.Name, id, dues[id], t.Schedule})
			} else if t.Kind == "pullRequests" || t.Kind == "issues" {
				openings = append(openings, workflowOpenedTrigger{workflow: summary.Name, id: id, since: dues[id], trigger: t})
			}
		}
	}
	for id := range dues {
		if !keep[id] {
			if _, err = tx.ExecContext(ctx, "DELETE FROM workflow_triggers WHERE trigger_id=?", id); err != nil {
				return err
			}
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	at := time.Now()
	for _, trigger := range schedules {
		if err := s.fireWorkflowSchedule(ctx, trigger, at, defs); err != nil && ctx.Err() == nil {
			fmt.Fprintln(os.Stderr, "workflow trigger", trigger.id, err)
		}
	}
	for _, trigger := range openings {
		if err := s.fireWorkflowOpened(ctx, trigger, at, opened, defs); err != nil && ctx.Err() == nil {
			fmt.Fprintln(os.Stderr, "workflow trigger", trigger.id, err)
		}
	}
	return s.pollWorkflowPullWatches(ctx, opened.watches)
}

func (s *Server) fireWorkflowSchedule(ctx context.Context, trigger workflowSchedule, at time.Time, defs map[string]workflows.Definition) error {
	if trigger.due != "" {
		ms, valid := legacyTime(trigger.due)
		if !valid {
			return fmt.Errorf("invalid due time %q", trigger.due)
		}
		delta := at.UnixMilli() - ms
		if delta < 0 {
			return nil
		}
		if trigger.schedule.Type != "fixed_time" || delta <= int64(10*time.Minute/time.Millisecond) {
			_, err := s.startWorkflow(ctx, object{"workflow": trigger.workflow, "input": object{"scheduledAt": trigger.due}, "idempotencyKey": "trigger:" + trigger.id + ":" + trigger.due}, defs)
			if err != nil {
				return err
			}
		}
	}
	next := nextWorkflowSchedule(trigger.schedule, at)
	if next.IsZero() {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO workflow_triggers(trigger_id,next_at) VALUES(?,?)
 ON CONFLICT(trigger_id) DO UPDATE SET next_at=excluded.next_at`, trigger.id, iso(next))
	return err
}

var dailyTriggerID = regexp.MustCompile(`^daily:\s*([01]?[0-9]|2[0-3]):([0-5][0-9])\s*:(all|[0-6](?:,[0-6])*|)$`)

func canonicalDailyID(id string) string {
	parts := dailyTriggerID.FindStringSubmatch(id)
	if parts == nil {
		return id
	}
	hour, _ := strconv.Atoi(parts[1])
	days := strings.Split(parts[3], ",")
	slices.Sort(days)
	days = slices.Compact(days)
	order := strings.Join(days, ",")
	if order == "" || len(days) == 7 {
		order = "all"
	}
	return fmt.Sprintf("daily:%02d:%s:%s", hour, parts[2], order)
}

func nextWorkflowSchedule(schedule *workflows.Schedule, at time.Time) time.Time {
	if schedule.Type == "interval" {
		return time.UnixMilli(at.UnixMilli() + int64(max(schedule.EveryMS, 60000)))
	}
	hourText, minuteText, ok := strings.Cut(strings.TrimSpace(schedule.TimeOfDay), ":")
	if !ok {
		return time.Time{}
	}
	hour, _ := strconv.Atoi(hourText)
	minute, _ := strconv.Atoi(minuteText)
	for offset := 0; offset <= 7; offset++ {
		date := at.AddDate(0, 0, offset)
		candidate := localScheduleTime(date, hour, minute)
		if candidate.After(at) && (len(schedule.Weekdays) == 0 || slices.Contains(schedule.Weekdays, int(candidate.Weekday()))) {
			return candidate
		}
	}
	return time.Time{}
}

// In an overlap the release uses the earlier instant. A nonexistent wall time advances by the gap.
func localScheduleTime(date time.Time, hour, minute int) time.Time {
	loc := date.Location()
	wall := time.Date(date.Year(), date.Month(), date.Day(), hour, minute, 0, 0, time.UTC)
	_, before := wall.Add(-24 * time.Hour).In(loc).Zone()
	_, after := wall.Add(24 * time.Hour).In(loc).Zone()
	first := wall.Add(-time.Duration(before) * time.Second).In(loc)
	if before == after || (first.Hour() == hour && first.Minute() == minute) {
		return first
	}
	second := wall.Add(-time.Duration(after) * time.Second).In(loc)
	if second.Hour() == hour && second.Minute() == minute {
		return second
	}
	return first
}
