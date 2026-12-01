package server

import (
	"cmp"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

func githubCheckStatus(c object) string {
	status := strings.ToUpper(str(c, "status"))
	if status != "" && status != "COMPLETED" {
		return "pending"
	}
	result, ok := c["conclusion"].(string)
	if !ok {
		result = str(c, "state")
	}
	switch strings.ToUpper(strings.TrimSpace(result)) {
	case "SUCCESS":
		return "success"
	case "ACTION_REQUIRED":
		return "action-required"
	case "FAILURE", "ERROR", "TIMED_OUT", "STARTUP_FAILURE":
		return "failure"
	case "CANCELLED":
		return "cancelled"
	case "SKIPPED":
		return "skipped"
	case "PENDING", "EXPECTED":
		return "pending"
	default:
		return "neutral"
	}
}

func checkTime(row object, status string) string {
	if status == "pending" {
		return "9999-12-31T23:59:59Z"
	}
	for _, key := range []string{"completedAt", "startedAt"} {
		if at := str(row, key); at != "" && at != "0001-01-01T00:00:00Z" {
			return at
		}
	}
	return ""
}

var checkTimestampParts = regexp.MustCompile(`(?i)^(\d{4}-\d\d-\d\d)t(\d\d:\d\d)(:\d\d)?(?:\.(\d+))?(z|[+-]\d\d:\d\d)$`)

func parseCheckTime(s string) (time.Time, string, bool) {
	m := checkTimestampParts.FindStringSubmatch(s)
	if m == nil {
		return time.Time{}, "", false
	}
	seconds := m[3]
	if seconds == "" {
		seconds = ":00"
	}
	hour := m[2]
	midnight := hour == "24:00" && seconds == ":00" && strings.Trim(m[4], "0") == ""
	if midnight {
		hour = "00:00"
	}
	t, err := time.Parse(time.RFC3339, m[1]+"T"+hour+seconds+strings.ToUpper(m[5]))
	if midnight {
		t = t.Add(24 * time.Hour)
	}
	return t, strings.TrimRight(m[4], "0"), err == nil
}

func olderCheck(a, b string) bool {
	ta, fa, ok := parseCheckTime(a)
	tb, fb, valid := parseCheckTime(b)
	if !ok || !valid {
		return a < b
	}
	if ta.Equal(tb) {
		return fa < fb
	}
	return ta.Before(tb)
}

type checkLineage struct{ workflow, event, name string }

func checkRun(c object) (object, checkLineage) {
	run := asObject(asObject(c["checkSuite"])["workflowRun"])
	return run, checkLineage{workflow: str(asObject(run["workflow"]), "id"), event: str(run, "event")}
}

func githubCheckRows(connection object) []any {
	rows := arrayField(connection, "nodes")
	newest := make(map[checkLineage]float64)
	for _, v := range rows {
		c := asObject(v)
		run, group := checkRun(c)
		if group.event != "pull_request" && group.event != "pull_request_target" {
			continue
		}
		n, _ := run["runNumber"].(float64)
		newest[group] = max(newest[group], n)
		group.name = str(c, "name")
		newest[group] = max(newest[group], n)
	}
	type checkKey struct{ workflow, name string }
	order := []checkKey{}
	checks := make(map[checkKey]object)
	times := make(map[checkKey]string)
	count := make(map[string]int)
	for _, v := range rows {
		c := asObject(v)
		name := cmp.Or(str(c, "name"), str(c, "context"))
		if name == "" {
			continue
		}
		status := githubCheckStatus(c)
		run, group := checkRun(c)
		if c["isRequired"] == true {
			group.name = name
		}
		if n, ok := run["runNumber"].(float64); ok && status == "cancelled" && n < newest[group] {
			continue
		}
		key := checkKey{str(asObject(run["workflow"]), "name"), name}
		at := checkTime(c, status)
		if prior, exists := times[key]; exists {
			if olderCheck(at, prior) {
				continue
			}
		} else {
			order = append(order, key)
			count[name]++
		}
		url := githubText(c, "detailsUrl")
		if url == nil {
			url = githubText(c, "targetUrl")
		}
		row := object{"name": name, "status": status, "description": githubText(c, "description"), "url": url}
		if required, ok := c["isRequired"].(bool); ok {
			row["required"] = required
		}
		checks[key], times[key] = row, at
	}
	result := make([]any, 0, len(order))
	for _, k := range order {
		row := checks[k]
		if count[k.name] > 1 && k.workflow != "" {
			row["name"] = k.workflow + " / " + k.name
		}
		result = append(result, row)
	}
	failed := func(v any) int {
		switch asObject(v)["status"] {
		case "failure", "cancelled":
			return 1
		}
		return 0
	}
	slices.SortStableFunc(result, func(a, b any) int { return failed(b) - failed(a) })
	return result
}

var workflowRunURL = regexp.MustCompile(`/actions/runs/(\d+)(?:/|$)`)

func appendWorkflowChecks(checks []any, runs []object, status, description string) []any {
	if len(runs) == 0 {
		return checks
	}
	represented := make(map[float64]bool)
	for _, v := range checks {
		c := asObject(v)
		if c["status"] != "action-required" && !(status == "pending" && c["status"] == "pending") {
			continue
		}
		if m := workflowRunURL.FindStringSubmatch(str(c, "url")); m != nil {
			id, err := strconv.ParseFloat(m[1], 64)
			if err == nil {
				represented[id] = true
			}
		}
	}
	for _, run := range runs {
		if represented[run["id"].(float64)] {
			continue
		}
		checks = append(checks, object{"name": cmp.Or(str(run, "name"), "Workflow run "+jsJSON(run["id"])), "status": status, "description": description, "url": githubText(run, "html_url")})
	}
	return checks
}

func (w pullWorkflowChecks) fields(pr object) object {
	rows := githubCheckRows(checkConnection(pr))
	rows = appendWorkflowChecks(rows, w.unfinished, "pending", "This workflow run has not finished.")
	rows = appendWorkflowChecks(rows, w.approvals, "action-required", "A maintainer must approve this workflow before it can run.")
	if w.unavailable {
		rows = append(rows, object{"name": "Workflow approval status", "status": "action-required", "description": "GitHub could not determine whether workflows are awaiting approval.", "url": nil, "placeholder": true})
	}
	v := object{"state": githubPullState(pr), "checks": rows}
	if !w.unavailable {
		v["workflowApprovalsRequired"] = float64(len(w.approvals))
	}
	return v
}
