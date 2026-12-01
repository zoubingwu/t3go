package server

import (
	"fmt"
	"math"
	"strings"
	"time"
)

var settlementSettingNames = []string{"sidebarAutoSettleAfterDays", "sidebarAutoSettleKeepPullRequests", "sidebarAutoSettleOnMerge"}

// Effect's JSON transport also represents non-finite numbers with string literals.
// The interval constraint rejects all three after decoding.
func validateSettlementPatch(patch object) error {
	for _, key := range settlementSettingNames {
		v, ok := patch[key]
		if !ok {
			continue
		}
		path := settingPath(`["patch"]`, key)
		if key == "sidebarAutoSettleAfterDays" {
			switch value := v.(type) {
			case string:
				switch value {
				case "Infinity", "-Infinity", "NaN":
					v = math.Inf(1)
				default:
					return fmt.Errorf("Expected %s\n  at %s", `"Infinity" | "-Infinity" | "NaN"`, path)
				}
			case nil, float64:
			default:
				return fmt.Errorf("Expected %s\n  at %s", `number | "Infinity" | "-Infinity" | "NaN" | null`, path)
			}
		}
		if _, err := projectSettingValue(key, v, path); err != nil {
			return err
		}
	}
	return nil
}

// Dates in snapshots can precede 1970. Reserve the minimum value for missing dates.
func settlementDate(t object, key string) int64 {
	if at, ok := legacyTime(rawString(t, key)); ok {
		return at
	}
	return math.MinInt64
}

func settlementBlocked(t object, now int64) bool {
	for _, msg := range arrayField(asObject(t["guestShare"]), "messages") {
		if asObject(msg)["status"] == "pending" {
			return true
		}
	}
	tasks, _ := t["pendingBackgroundTasks"].([]object)
	for _, task := range tasks {
		if task["awaited"] == true || task["kind"] == "subagent" || task["kind"] == "background_task" || strings.HasPrefix(rawString(task, "taskId"), "pull-request-watch:") {
			return true
		}
	}
	prompt := settlementDate(t, "latestUserMessageAt")
	ended := settlementDate(t, "latestRunCompletedAt")
	if t["status"] != "failed" && prompt >= now-120_000 && prompt <= now+120_000 && (t["latestRunId"] == nil || prompt > max(ended, settlementDate(t, "latestRunStartedAt"), settlementDate(t, "latestRunRequestedAt"))) {
		return true
	}
	if settlementDate(t, "snoozedUntil") <= now {
		return false
	}
	snoozed := settlementDate(t, "snoozedAt")
	return t["status"] != "failed" || (snoozed != math.MinInt64 && ended <= snoozed)
}

type settlementSettings struct {
	days            *float64
	onMerge, keepPR bool
}

func (p settlementSettings) overlay(v object) settlementSettings {
	if n, ok := v["sidebarAutoSettleAfterDays"]; ok {
		p.days = nil
		if days, ok := n.(float64); ok {
			p.days = &days
		}
	}
	if val, ok := v["sidebarAutoSettleOnMerge"].(bool); ok {
		p.onMerge = val
	}
	if val, ok := v["sidebarAutoSettleKeepPullRequests"].(bool); ok {
		p.keepPR = val
	}
	return p
}

func (p settlementSettings) settledAt(t object, now int64) string {
	activity := max(settlementDate(t, "latestUserMessageAt"), settlementDate(t, "latestRunRequestedAt"), settlementDate(t, "latestRunStartedAt"), settlementDate(t, "latestRunCompletedAt"))
	if activity == math.MinInt64 {
		activity = settlementDate(t, "createdAt")
	}
	hasPR := t["linkedPullRequest"] != nil || t["branchPullRequest"] != nil
	var open bool
	var last object
	var lastAt int64 = math.MinInt64
	for _, entry := range arrayField(t, "pullRequests") {
		link := asObject(entry)
		if link["source"] == "stack-dismissed" {
			continue
		}
		pr := asObject(link["snapshot"])
		if pr == nil {
			return ""
		}
		if pr["state"] == "open" {
			open, hasPR = true, true
			continue
		}
		key := "closedAt"
		if pr["state"] == "merged" {
			key = "mergedAt"
		}
		at := settlementDate(pr, key)
		if at < settlementDate(link, "linkedAt") {
			continue
		}
		hasPR = true
		if last == nil || at > lastAt {
			last, lastAt = pr, at
		}
	}
	if !open && last != nil && (last["state"] == "closed" || p.onMerge && last["state"] == "merged") && lastAt >= max(settlementDate(t, "createdAt"), settlementDate(t, "latestResumingMessageAt")) {
		return iso(time.UnixMilli(activity))
	}
	if p.days == nil || p.keepPR && hasPR {
		return ""
	}
	if wake := settlementDate(t, "snoozedUntil"); wake <= now {
		activity = max(activity, wake)
	}
	activity = max(activity, settlementDate(t, "lastSnoozeWakeAt"))
	if float64(activity) < float64(now)-*p.days*86_400_000 {
		return iso(time.UnixMilli(activity))
	}
	return ""
}
