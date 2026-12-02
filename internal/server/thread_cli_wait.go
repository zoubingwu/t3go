package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
)

var ErrThreadNeedsInput = errors.New("is waiting for an answer. Open it in T3 Code to respond.")

type cliWaitRun struct {
	RunID, Status string
	Ordinal       int
}
type cliWaitReply struct {
	ThreadID, Status string
	RunID            *string
	TimedOut         bool
	ResultRun        *cliWaitRun
	Output           json.RawMessage
}

func (m *threadToolClient) waitThreadSlice(ctx context.Context, id, run string, ms int, settled bool) (cliWaitReply, error) {
	args := object{"threadId": id, "timeoutMs": ms}
	if run != "" {
		args["runId"] = run
	}
	if settled {
		args["untilDelegatedWorkSettled"] = true
	}
	var reply cliWaitReply
	err := m.call(ctx, "t3_thread_wait", args, &reply)
	if err == nil && (reply.ThreadID == "" || reply.Status == "") {
		err = unexpectedTool("t3_thread_wait")
	}
	return reply, err
}

func (m *threadToolClient) threadNeedsInput(ctx context.Context, id string) (bool, error) {
	p, err := m.readTimelinePage(ctx, id, object{"limit": 1})
	if err != nil {
		return false, err
	}
	var t struct{ PendingRequestCount int }
	if json.Unmarshal(p.Thread, &t) != nil {
		return false, unexpectedTool("t3_thread_read")
	}
	return t.PendingRequestCount > 0, nil
}

func (m *threadToolClient) laterThreadRuns(ctx context.Context, id, run string) ([]cliWaitRun, bool, error) {
	var page struct{ RecentRuns []cliWaitRun }
	if err := m.call(ctx, "t3_thread_read", object{"threadId": id, "limit": 1, "runLimit": 50}, &page); err != nil {
		return nil, false, err
	}
	i := slices.IndexFunc(page.RecentRuns, func(v cliWaitRun) bool { return v.RunID == run })
	if i < 0 {
		return nil, true, nil
	}
	ordinal := page.RecentRuns[i].Ordinal
	later := slices.DeleteFunc(page.RecentRuns, func(v cliWaitRun) bool { return v.Ordinal <= ordinal })
	if len(later) == 0 {
		return later, false, nil
	}
	sent := false
	_, err := m.visitTimeline(ctx, id, "messages", -1, nil, func(item cliTimelineItem) {
		if item.Type == "user_message" && item.RunID != nil && slices.ContainsFunc(later, func(v cliWaitRun) bool { return v.RunID == *item.RunID }) {
			sent = true
		}
	})
	return later, sent, err
}

func (m *threadToolClient) waitForWake(ctx context.Context, id, run string) (bool, error) {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for range 20 {
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-ticker.C:
		}
		later, sent, err := m.laterThreadRuns(ctx, id, run)
		if err != nil || sent || len(later) > 0 {
			return !sent && len(later) > 0, err
		}
	}
	return false, nil
}

func (m *threadToolClient) waitOwnRun(ctx context.Context, id, run string) (cliWaitReply, error) {
	for {
		reply, err := m.waitThreadSlice(ctx, id, run, 15000, false)
		if err != nil || !reply.TimedOut {
			return reply, err
		}
		needs, err := m.threadNeedsInput(ctx, id)
		if err != nil {
			return reply, err
		}
		if needs {
			return m.waitThreadSlice(ctx, id, run, 1, false)
		}
	}
}

func (m *threadToolClient) settledThreadRun(ctx context.Context, id, run string, own cliWaitReply) (cliWaitReply, error) {
	finalRun := run
	if own.RunID != nil {
		finalRun = *own.RunID
	}
	outlived := false
	for {
		waited, err := m.waitThreadSlice(ctx, id, run, 15000, true)
		if err != nil {
			return own, err
		}
		later, sent, err := m.laterThreadRuns(ctx, id, finalRun)
		settled := own
		if waited.Output != nil {
			settled.Output = waited.Output
		}
		if err != nil || sent {
			return settled, err
		}
		if waited.TimedOut {
			outlived = true
			needs, err := m.threadNeedsInput(ctx, id)
			if err != nil || needs {
				return waited, err
			}
			continue
		}
		result := waited.ResultRun
		if result != nil && slices.ContainsFunc(later, func(v cliWaitRun) bool { return v.RunID == result.RunID }) {
			settled.RunID, settled.Status = &result.RunID, result.Status
			return settled, nil
		}
		if !outlived {
			return settled, nil
		}
		if slices.ContainsFunc(later, func(v cliWaitRun) bool {
			return !slices.Contains([]string{"completed", "failed", "cancelled", "interrupted", "rolled_back"}, v.Status)
		}) {
			continue
		}
		if len(later) == 0 {
			found, err := m.waitForWake(ctx, id, finalRun)
			if err != nil {
				return settled, err
			}
			if found {
				continue
			}
		}
		return settled, nil
	}
}

func (m *threadToolClient) runResultText(ctx context.Context, id, run, kind string) (*string, error) {
	view := "messages"
	if kind == "error" {
		view = "activity"
	}
	var last cliTimelineItem
	_, err := m.visitTimeline(ctx, id, view, -1, nil, func(item cliTimelineItem) {
		if item.Type == kind && item.RunID != nil && *item.RunID == run {
			last = item
		}
	})
	if err != nil || last.ItemID == "" {
		return nil, err
	}
	text, err := m.fullItemText(ctx, id, last)
	return &text, err
}

func (m *threadToolClient) finishThreadRun(ctx context.Context, id, run string, asJSON, follow bool) error {
	result, err := m.waitOwnRun(ctx, id, run)
	if err == nil && !result.TimedOut && result.Status == "completed" && follow {
		result, err = m.settledThreadRun(ctx, id, run, result)
	}
	if err != nil {
		return err
	}
	status := result.Status
	if result.TimedOut {
		status = "waiting"
	} else if result.RunID != nil {
		run = *result.RunID
	}
	var reply, reason *string
	switch status {
	case "completed":
		reply, err = m.runResultText(ctx, id, run, "assistant_message")
	case "waiting":
	default:
		reason, err = m.runResultText(ctx, id, run, "error")
	}
	if err != nil {
		return err
	}
	if asJSON {
		out := object{"threadId": id, "runId": run, "status": status, "reply": reply, "error": reason}
		if !result.TimedOut && result.Output != nil {
			out["output"] = result.Output
		}
		fmt.Println(orderedIdentityJSON(out, "threadId", "runId", "status", "reply", "error", "output"))
	} else if reply != nil {
		fmt.Println(*reply)
	}
	if result.TimedOut {
		return fmt.Errorf("Thread %s %w", id, ErrThreadNeedsInput)
	}
	if status != "completed" {
		if reason != nil {
			return fmt.Errorf("Thread %s stopped with status %s: %s", id, status, *reason)
		}
		return fmt.Errorf("Thread %s stopped with status %s.", id, status)
	}
	return nil
}
