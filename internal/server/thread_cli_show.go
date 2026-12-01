package server

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

type cliTimelineItem struct {
	Position                      int
	ItemID, Type, CreatedBy, Text string
	RunID                         *string
	TextTruncated                 bool
	NextTextOffset                *int
}
type cliTimelinePage struct {
	Thread       json.RawMessage
	Items        []cliTimelineItem
	HasMore      bool
	NextPosition *int
}

func (m *threadToolClient) readTimelinePage(ctx context.Context, id string, args object) (cliTimelinePage, error) {
	args["threadId"], args["runLimit"] = id, 1
	var page cliTimelinePage
	err := m.call(ctx, "t3_thread_read", args, &page)
	if err == nil && (page.Items == nil || rawObjectField(page.Thread, "threadId") == nil) {
		err = unexpectedTool("t3_thread_read")
	}
	return page, err
}

func (m *threadToolClient) fullItemText(ctx context.Context, id string, item cliTimelineItem) (string, error) {
	var text strings.Builder
	text.WriteString(item.Text)
	for item.TextTruncated && item.NextTextOffset != nil {
		offset := *item.NextTextOffset
		page, err := m.readTimelinePage(ctx, id, object{"itemId": item.ItemID, "textOffset": offset, "maxCharsPerItem": 20000})
		if err != nil {
			return "", err
		}
		i := slices.IndexFunc(page.Items, func(row cliTimelineItem) bool { return row.ItemID == item.ItemID })
		if i < 0 {
			break
		}
		item = page.Items[i]
		if item.TextTruncated && item.NextTextOffset != nil && *item.NextTextOffset <= offset {
			return "", unexpectedTool("t3_thread_read")
		}
		text.WriteString(item.Text)
	}
	return text.String(), nil
}

func (m *threadToolClient) visitTimeline(ctx context.Context, id, view string, after int, end *int, visit func(cliTimelineItem)) (json.RawMessage, error) {
	for {
		p, err := m.readTimelinePage(ctx, id, object{"afterPosition": after, "view": view, "limit": 100, "maxCharsPerItem": 20000})
		if err != nil {
			return nil, err
		}
		for _, entry := range p.Items {
			if end == nil || entry.Position < *end {
				visit(entry)
			}
		}
		if !p.HasMore || p.NextPosition == nil || end != nil && *p.NextPosition >= *end-1 {
			return p.Thread, nil
		}
		if *p.NextPosition <= after {
			return nil, unexpectedTool("t3_thread_read")
		}
		after = *p.NextPosition
	}
}

// Later pages refresh mutable thread fields while the first page supplies the PR preview.
func mergeThreadDetail(first, latest json.RawMessage) json.RawMessage {
	fields := policyFields(first)
	var overrides map[string]json.RawMessage
	_ = json.Unmarshal(latest, &overrides)
	for i, f := range fields {
		if v, ok := overrides[f.name]; ok {
			fields[i].raw = v
			delete(overrides, f.name)
		}
	}
	for _, f := range policyFields(latest) {
		if overrides[f.name] != nil {
			fields = append(fields, f)
		}
	}
	return policyObject(fields)
}

func (m *threadToolClient) latestMessages(ctx context.Context, id string, count int) (json.RawMessage, []cliTimelineItem, error) {
	first, err := m.readTimelinePage(ctx, id, object{"limit": 1})
	if err != nil {
		return nil, nil, err
	}
	var head struct{ ItemCount int }
	if err := json.Unmarshal(first.Thread, &head); err != nil {
		return nil, nil, err
	}
	thread := first.Thread
	var messages []cliTimelineItem
	var end *int
	start, span := head.ItemCount, max(count, 100)
	for {
		start = max(0, start-span)
		var window []cliTimelineItem
		last, err := m.visitTimeline(ctx, id, "messages", start-1, end, func(item cliTimelineItem) {
			if item.Type == "assistant_message" || item.Type == "user_message" {
				window = append(window, item)
			}
		})
		if err != nil {
			return nil, nil, err
		}
		thread = mergeThreadDetail(thread, last)
		messages = append(window, messages...)
		if len(messages) >= count || start == 0 {
			break
		}
		before := start
		end = &before
		span *= 2
	}
	return thread, messages[max(0, len(messages)-count):], nil
}

func (m *threadToolClient) showThread(ctx context.Context, id string, count int, asJSON bool) error {
	thread, items, err := m.latestMessages(ctx, id, count)
	if err != nil {
		return err
	}
	var t struct {
		Title, ThreadID, Status, ProviderInstanceID, Model string
		Branch, WorktreePath, LatestRunID                  *string
		PendingRequestCount                                int
	}
	if json.Unmarshal(thread, &t) != nil {
		return unexpectedTool("t3_thread_read")
	}
	type message struct {
		Role  string  `json:"role"`
		RunID *string `json:"runId"`
		Text  string  `json:"text"`
	}
	messages := make([]message, 0, len(items))
	for _, entry := range items {
		role := "user"
		if entry.Type == "assistant_message" {
			role = "assistant"
		} else if entry.CreatedBy == "system" {
			role = "system"
		}
		text, err := m.fullItemText(ctx, id, entry)
		if err != nil {
			return err
		}
		messages = append(messages, message{role, entry.RunID, text})
	}
	var reason *string
	if t.LatestRunID != nil && slices.Contains([]string{"failed", "cancelled", "interrupted", "rolled_back"}, t.Status) {
		var last cliTimelineItem
		_, err := m.visitTimeline(ctx, id, "activity", -1, nil, func(item cliTimelineItem) {
			if item.Type == "error" && item.RunID != nil && *item.RunID == *t.LatestRunID {
				last = item
			}
		})
		if err != nil {
			return err
		}
		if last.ItemID != "" {
			text, err := m.fullItemText(ctx, id, last)
			if err != nil {
				return err
			}
			reason = &text
		}
	}
	if asJSON {
		raw := orderedIdentityJSON(object{"thread": thread, "messages": messages, "error": reason}, "thread", "messages", "error")
		fmt.Println(raw)
		return nil
	}
	fmt.Println(t.Title)
	fmt.Printf("%s  %s  %s/%s\n", t.ThreadID, t.Status, t.ProviderInstanceID, t.Model)
	if t.WorktreePath != nil {
		branch := "(no branch)"
		if t.Branch != nil {
			branch = *t.Branch
		}
		fmt.Printf("%s  %s\n", branch, *t.WorktreePath)
	}
	if t.PendingRequestCount > 0 {
		fmt.Printf("Waiting for %d answer(s).\n", t.PendingRequestCount)
	}
	if reason != nil {
		fmt.Println("Error: " + *reason)
	}
	for _, msg := range messages {
		fmt.Printf("\n[%s]\n%s\n", msg.Role, msg.Text)
	}
	return nil
}
