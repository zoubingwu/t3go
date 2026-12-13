package server

import (
	"cmp"
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"time"

	weburl "github.com/nationallibraryofnorway/whatwg-url/url"
	"golang.org/x/text/cases"
	"golang.org/x/text/collate"
	"golang.org/x/text/language"
)

//go:embed mcp_thread_list_tool.json
var mcpThreadListSchema []byte

func mcpStatusIssues(value any) []string {
	list, ok := value.([]any)
	if !ok {
		return []string{"Expected array | null\n  at [\"statuses\"]"}
	}
	const run = `"preparing" | "queued" | "starting" | "running" | "waiting" | "completed" | "interrupted" | "failed" | "cancelled" | "rolled_back"`
	valid := strings.Split(strings.ReplaceAll(run, `"`, ""), " | ")
	var issues []string
	for i, v := range list {
		status, ok := v.(string)
		if status == "idle" || slices.Contains(valid, status) {
			continue
		}
		expected := run
		if !ok {
			expected = `"idle" | ` + run
		}
		issues = append(issues, fmt.Sprintf("Expected %s\n  at [\"statuses\"][%d]", expected, i))
	}
	if len(issues) == 0 && len(list) > 10 {
		return []string{"Expected a value with a length of at most 10\n  at [\"statuses\"]"}
	}
	return issues
}

func (s *Server) mcpThreadList(ctx context.Context, caller mcpCaller, args object) (object, error) {
	tx, err := s.exportReaders.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var callerProject string
	if caller.thread != "" {
		err = tx.QueryRowContext(ctx, "SELECT project_id FROM orchestration_v2_projection_threads WHERE thread_id=?", caller.thread).Scan(&callerProject)
		if err != nil {
			return nil, err
		}
	}
	var project any
	if args["allProjects"] != true {
		id := strings.Trim(rawString(args, "projectId"), jsWhitespace)
		if id != "" {
			if _, err := projectFrom(tx, id); errors.Is(err, sql.ErrNoRows) {
				return nil, &mcpRefusal{"invalid_request", "Project " + id + " was not found."}
			} else if err != nil {
				return nil, err
			}
		} else {
			id = callerProject
		}
		if id == "" {
			return nil, &mcpRefusal{"target_required", "Pass projectId, or allProjects: true for every project. This MCP client is not running inside a T3 thread."}
		}
		project = id
	}
	ids, err := mcpListedIDs(ctx, tx, project, args)
	if err != nil {
		return nil, err
	}
	cursor, _ := args["cursor"].(float64)
	limit := 10
	if n, ok := args["limit"].(float64); ok {
		limit = int(min(n, 100))
	}
	statuses := arrayField(args, "statuses")
	total := len(ids)
	pageBounds := func(n int) (int, int) {
		start := int(min(cursor, float64(n)))
		return start, min(start+limit, n)
	}
	filterShell := len(statuses) > 0 || args["snoozed"] != nil
	if !filterShell {
		a, b := pageBounds(total)
		ids = ids[a:b]
	}
	var rows []object
	if len(ids) > 0 {
		all, err := shellThreadRows(tx, "t.thread_id IN (SELECT value FROM json_each(?))", jsonValue(ids))
		if err != nil {
			return nil, err
		}
		byID := indexRecords(all, "id")
		now := time.Now().UnixMilli()
		for _, id := range ids {
			t := byID[id]
			if t == nil {
				continue
			}
			status, snoozed := mcpListedStatus(t), mcpListedSnooze(t, now)
			if len(statuses) > 0 && !slices.Contains(statuses, any(status)) || args["snoozed"] != nil && args["snoozed"] != snoozed {
				continue
			}
			t["status"], t["snoozed"] = status, snoozed
			rows = append(rows, t)
		}
	}
	if filterShell {
		total = len(rows)
		a, b := pageBounds(total)
		rows = rows[a:b]
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	items := make([]json.RawMessage, 0, len(rows))
	for _, t := range rows {
		items = append(items, s.mcpListedItem(caller, t))
	}
	result := object{"projectId": project, "currentThreadId": nil, "threads": items, "nextCursor": nil, "total": total}
	if caller.thread != "" {
		result["currentThreadId"] = caller.thread
	}
	if cursor+float64(limit) < float64(total) {
		result["nextCursor"] = int(cursor) + limit
	}
	return mcpToolResult(orderedIdentityJSON(result, "projectId", "currentThreadId", "threads", "nextCursor", "total")), nil
}

func mcpListedIDs(ctx context.Context, tx *sql.Tx, project any, args object) ([]string, error) {
	query := `SELECT thread_id,title,updated_at FROM orchestration_v2_projection_threads
WHERE deleted_at IS NULL AND archived_at IS NULL AND json_extract(payload_json,'$.lineage.sideChat') IS NOT 1`
	var params []any
	if project != nil {
		query += " AND project_id=?"
		params = append(params, project)
	}
	if args["includeSubagents"] == false {
		query += ` AND json_extract(payload_json,'$.lineage.workflowStep') IS NOT 1 AND json_extract(payload_json,'$.lineage.relationshipToParent') IS NOT 'subagent' AND json_extract(payload_json,'$.delegatedFrom') IS NULL`
	}
	if v, ok := args["settled"].(bool); ok {
		query += " AND (json_extract(payload_json,'$.settledOverride') IS 'settled')=?"
		params = append(params, v)
	}
	rows, err := tx.QueryContext(ctx, query, params...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type candidate struct {
		id      string
		updated int64
	}
	var candidates []candidate
	lower := cases.Lower(language.AmericanEnglish)
	titleFilter := lower.String(strings.Trim(rawString(args, "titleContains"), jsWhitespace))
	for rows.Next() {
		var id, title, updated string
		if err := rows.Scan(&id, &title, &updated); err != nil {
			return nil, err
		}
		if titleFilter != "" && !strings.Contains(lower.String(title), titleFilter) {
			continue
		}
		ms, _ := legacyTime(updated)
		candidates = append(candidates, candidate{id, ms})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	order := collate.New(language.AmericanEnglish)
	slices.SortStableFunc(candidates, func(a, b candidate) int {
		if c := cmp.Compare(b.updated, a.updated); c != 0 {
			return c
		}
		return order.CompareString(b.id, a.id)
	})
	ids := make([]string, len(candidates))
	for i, c := range candidates {
		ids[i] = c.id
	}
	return ids, nil
}

func mcpListedStatus(t object) string {
	if active := rawString(t, "activityRunStatus"); active != "" {
		return active
	}
	status := rawString(t, "status")
	if status != "failed" {
		tasks, _ := t["pendingBackgroundTasks"].([]object)
		for _, v := range tasks {
			if v["awaited"] == true || v["kind"] == "subagent" || v["kind"] == "background_task" {
				return "waiting"
			}
		}
	}
	return status
}

func mcpListedSnooze(t object, now int64) bool {
	count, _ := t["pendingGuestMessageCount"].(float64)
	if count > 0 || settlementDate(t, "snoozedUntil") <= now {
		return false
	}
	at := settlementDate(t, "snoozedAt")
	if r := asObject(t["pendingRuntimeRequest"]); r != nil && (r["kind"] != "user_input" || at == math.MinInt64 || settlementDate(r, "createdAt") > at) {
		return false
	}
	return t["status"] != "failed" || at != math.MinInt64 && settlementDate(t, "latestRunCompletedAt") <= at
}

func mcpHostedSegment(id string) string {
	var b strings.Builder
	for i := 0; i < len(id); i++ {
		c := id[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func mcpHostedOrigin() string {
	u, err := weburl.Parse(os.Getenv("T3CODE_HOSTED_APP_URL"))
	if err == nil && u.Pathname() == "/" && u.Search() == "" && u.Hash() == "" {
		loopback := slices.Contains([]string{"localhost", "127.0.0.1", "[::1]"}, u.Hostname())
		if u.Scheme() == "https" || (u.Scheme() == "http" && loopback) {
			return u.Protocol() + "//" + u.Host()
		}
	}
	return "https://app.t3.codes"
}

func (s *Server) mcpThreadLink(caller mcpCaller, id, title string) string {
	if caller.thread == "" && caller.Peer != 1 {
		return mcpHostedOrigin() + "/threads/" + mcpHostedSegment(s.id) + "/" + mcpHostedSegment(id)
	}
	href := "t3-thread://v2/" + s.id + "/" + id
	label := strings.Join(strings.FieldsFunc(title, func(r rune) bool { return strings.ContainsRune(jsWhitespace+"[]\\", r) }), " ")
	if label == "" {
		return "<" + href + ">"
	}
	if strings.ContainsAny(href, "()") {
		href = "<" + href + ">"
	}
	return "[" + label + "](" + href + ")"
}

func mcpPullPreview(t object) ([]json.RawMessage, int, int) {
	var links []object
	count := 0
	for _, entry := range arrayField(t, "pullRequests") {
		if !visiblePullLink(entry) {
			continue
		}
		count++
		link := asObject(entry)
		snap := asObject(link["snapshot"])
		if snap["state"] != "closed" && snap["state"] != "merged" {
			links = append(links, link)
		}
	}
	updated := func(v object) int64 {
		if snap := asObject(v["snapshot"]); snap["updatedAt"] != nil {
			return settlementDate(snap, "updatedAt")
		}
		return settlementDate(v, "linkedAt")
	}
	slices.SortStableFunc(links, func(a, b object) int {
		if (a["watch"] != nil) != (b["watch"] != nil) {
			if a["watch"] != nil {
				return -1
			}
			return 1
		}
		return cmp.Compare(updated(b), updated(a))
	})
	limit := min(5, len(links))
	preview := make([]json.RawMessage, 0, limit)
	for _, link := range links[:limit] {
		row := object{"host": storedPullKey(link).host, "repository": link["repository"], "number": link["number"], "url": link["url"], "source": link["source"], "state": asObject(link["snapshot"])["state"], "watching": link["watch"] != nil, "watchStartedAt": asObject(link["watch"])["startedAt"]}
		preview = append(preview, json.RawMessage(orderedIdentityJSON(row, "host", "repository", "number", "url", "source", "state", "watching", "watchStartedAt")))
	}
	return preview, count, len(links)
}

func (s *Server) mcpListedItem(caller mcpCaller, t object) json.RawMessage {
	s.prepareMcpThread(caller, t)
	t["waitingForInput"] = t["pendingRuntimeRequest"] != nil
	return json.RawMessage(orderedIdentityJSON(t, strings.Fields("threadId projectId title link createdBy creationSource status latestRunId providerInstanceId model runtimeMode interactionMode linkedPullRequest pullRequests pullRequestCount openPullRequestCount settled settledAt snoozed snoozedUntil pinned group blockedOnThreadWait pendingBackgroundTasks waitingForInput parentThreadId relationshipToParent delegatedFrom itemCount createdAt updatedAt")...))
}

func (s *Server) prepareMcpThread(caller mcpCaller, t object) {
	if t["group"] == nil || !s.groupsEnabled() {
		delete(t, "group")
	} else {
		t["group"] = json.RawMessage(orderedIdentityJSON(asObject(t["group"]), "id", "name"))
	}
	t["threadId"] = t["id"]
	t["link"] = s.mcpThreadLink(caller, rawString(t, "id"), rawString(t, "title"))
	model, lineage := asObject(t["modelSelection"]), asObject(t["lineage"])
	t["providerInstanceId"], t["model"] = model["instanceId"], model["model"]
	t["parentThreadId"], t["relationshipToParent"] = lineage["parentThreadId"], lineage["relationshipToParent"]
	t["pinned"], t["settled"] = t["pinnedAt"] != nil, t["settledOverride"] == "settled"
	if t["settled"] != true {
		t["settledAt"] = nil
	}
	if t["snoozed"] != true {
		t["snoozedUntil"] = nil
	}
	for _, k := range []string{"createdAt", "updatedAt", "settledAt", "snoozedUntil"} {
		if t[k] != nil {
			t[k] = legacyDate(t[k], rawString(t, k))
		}
	}
	t["linkedPullRequest"] = asObject(t["linkedPullRequest"])
	if p := asObject(t["linkedPullRequest"]); p != nil {
		t["linkedPullRequest"] = json.RawMessage(orderedIdentityJSON(p, "projectId", "repository", "number", "url"))
	}
	t["pullRequests"], t["pullRequestCount"], t["openPullRequestCount"] = mcpPullPreview(t)
	if d := asObject(t["delegatedFrom"]); d != nil {
		t["delegatedFrom"] = json.RawMessage(orderedIdentityJSON(d, "environmentId", "threadId", "title"))
	} else {
		delete(t, "delegatedFrom")
	}
	tasks, _ := t["pendingBackgroundTasks"].([]object)
	work := make([]json.RawMessage, 0, len(tasks))
	for _, task := range tasks {
		if task["kind"] != "subagent" {
			delete(task, "childThreadId")
		}
		work = append(work, json.RawMessage(orderedIdentityJSON(task, "taskId", "kind", "description", "awaited", "childThreadId")))
	}
	t["blockedOnThreadWait"], t["pendingBackgroundTasks"], t["itemCount"] = t["blockedOnThreadWait"] == true, work, t["visibleItemCount"]
}
