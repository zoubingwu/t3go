package server

import (
	"database/sql"
	"slices"
	"strings"
	"time"
)

func (s *Server) groupsEnabled() bool {
	settings, err := s.settings()
	return err == nil && settings["threadGroupsEnabled"] == true
}

func sameThreadGroup(a, b any) bool {
	x, y := asObject(a), asObject(b)
	return x["id"] == y["id"] && x["name"] == y["name"]
}

func isProjectedThreadCommand(op string) bool {
	_, ok := storageContracts.Roots[op]
	return (op == "notification.delivery.accept" || op == retryPreparation || op == "checkpoint.rollback" || op == "provider.switch" || op == "provider-session.detach" || op == "subagent.stop" || op == "run.interrupt" || op == queuePromote || op == "queue.resume" || strings.HasPrefix(op, "thread.") || strings.HasPrefix(op, "queued-run.")) && ok
}

func (c sidebarCommand) apply(tx *sql.Tx, t, input object, ts string) (string, object, string, error) {
	if c.guest != nil {
		return c.guest.apply(t, input, ts)
	}
	if c.op == "thread.visit" || c.op == "thread.mark-unread" {
		return c.updateReadState(tx, t, input, ts)
	}
	if c.op == "thread.pull-request.watch" {
		return setThreadPullWatch(t, input, ts)
	}
	if c.op == reopenWatchChecks || c.op == "thread.pull-request.link" || c.op == "thread.pull-request.unlink" || c.op == "thread.pull-request-link.sync" {
		return threadPullChange(t, input, ts)
	}
	if c.op == "thread.issue.link" || c.op == "thread.issue.unlink" {
		updateIssueLinks(t, input, ts)
		return "thread.issue-synced", t, "", nil
	}
	if c.op == "thread.group.set" {
		if !c.groupsEnabled {
			return "", nil, "Thread groups is off on this machine. Turn it on in its Settings → Labs.", nil
		}
		if expected, ok := input["expectedGroup"]; ok && !sameThreadGroup(expected, t["group"]) {
			return "", nil, "The thread group changed. Review its membership and try again.", nil
		}
		if sameThreadGroup(input["group"], t["group"]) {
			return "", nil, "", nil
		}
		t["group"] = input["group"]
		return "thread.tags-updated", t, "", nil
	}
	if t["archivedAt"] != nil && c.op != "thread.tag.set" {
		return "", nil, "Thread " + c.thread + " is archived.", nil
	}
	var event string
	switch c.op {
	case "thread.pull-request.sync":
		return syncThreadBranchPull(tx, t, input, ts)
	case "thread.tag.set":
		tag := input["tag"]
		tags := arrayField(t, "tags")
		if tags == nil {
			tags = []any{}
		}
		if input["tagged"] == true {
			if !slices.Contains(tags, tag) {
				tags = append(tags, tag)
			}
		} else {
			tags = slices.DeleteFunc(tags, func(v any) bool { return v == tag })
		}
		t["tags"] = tags
		event = "thread.tags-updated"
	case "thread.pin":
		if t["pinnedAt"] == nil {
			t["pinnedAt"], t["updatedAt"] = ts, ts
			if input["orderKey"] != nil {
				t["pinOrderKey"] = input["orderKey"]
			}
		}
		if t["settledOverride"] == "settled" {
			t["settledOverride"], t["settledAt"], t["unsettledAt"], t["updatedAt"] = "active", nil, ts, ts
		}
		wakeThread(t, ts)
		event = "thread.pinned"
	case "thread.unpin":
		if t["pinnedAt"] != nil {
			t["updatedAt"] = ts
		}
		t["pinnedAt"], t["pinOrderKey"] = nil, nil
		event = "thread.unpinned"
	case "thread.pin.reorder":
		if t["pinnedAt"] == nil {
			return "", nil, "Thread " + c.thread + " is not pinned and cannot be reordered.", nil
		}
		if t["pinOrderKey"] != input["orderKey"] {
			t["updatedAt"] = ts
		}
		t["pinOrderKey"] = input["orderKey"]
		event = "thread.pin-reordered"
	case "thread.active.reorder":
		if t["pinnedAt"] != nil || t["settledOverride"] == "settled" {
			return "", nil, "Thread " + c.thread + " is not active and cannot be reordered.", nil
		}
		t["activeOrderKey"], t["activeOrderAt"] = input["orderKey"], ts
		event = "thread.active-reordered"
	case "thread.unsnooze":
		wakeThread(t, ts)
		event = "thread.unsnoozed"
	case "thread.snooze":
		wake, detail, err := c.snoozeTime(tx, input, ts)
		if detail != "" || err != nil {
			return "", nil, detail, err
		}
		t["snoozedUntil"], t["snoozedAt"], t["updatedAt"] = wake, ts, ts
		if recovery := asObject(t["limitRecovery"]); recovery != nil {
			recovery["snooze"] = false
		} else {
			t["limitRecovery"] = nil
		}
		event = "thread.snoozed"
	case "thread.auto-settle.set":
		if input["enabled"] == true {
			if t["autoSettleDisabledAt"] != nil {
				t["updatedAt"] = ts
			}
			t["autoSettleDisabledAt"] = nil
		} else if t["autoSettleDisabledAt"] == nil {
			t["autoSettleDisabledAt"], t["updatedAt"] = ts, ts
		}
		event = "thread.auto-settle-set"
	case "thread.unsettle":
		anchor, has := input["restoreUnsettledAt"]
		if anchor != nil {
			date, ok := legacyTime(rawString(input, "restoreUnsettledAt"))
			if !ok {
				return "", nil, "Thread " + c.thread + " unsettle anchor " + rawString(input, "restoreUnsettledAt") + " is not a valid time.", nil
			}
			anchor = iso(time.UnixMilli(date))
		}
		if t["settledOverride"] != "active" {
			if !has {
				anchor = ts
			}
			t["unsettledAt"], t["updatedAt"] = anchor, ts
		} else if t["unsettledAt"] == nil {
			t["unsettledAt"] = nil
		}
		t["settledOverride"], t["settledAt"] = "active", nil
		event = "thread.unsettled"
	}
	return event, t, "", nil
}

func wakeThread(t object, ts string) {
	if t["snoozedUntil"] != nil {
		t["lastSnoozeWakeAt"], t["updatedAt"] = ts, ts
	}
	t["snoozedUntil"], t["snoozedAt"] = nil, nil
}
