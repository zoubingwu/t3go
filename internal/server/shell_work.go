package server

import (
	"database/sql"
	"fmt"
	"golang.org/x/text/collate"
	"golang.org/x/text/language"
	"maps"
	"regexp"
	"slices"
	"strings"
)

type shellWork struct{ providers, items []object }

func loadShellWork(tx *sql.Tx, threads []object) (map[string]*shellWork, error) {
	groups := map[string]*shellWork{}
	active := []string{}
	for _, t := range threads {
		groups[rawString(t, "id")] = &shellWork{}
		if t["_activeStatus"] == "running" {
			active = append(active, rawString(t, "activeRunId"))
		}
	}
	if len(groups) == 0 {
		return groups, nil
	}
	ids := jsonValue(cohortIDs(threads, "id"))
	for _, read := range []struct {
		schema, query string
		args          []any
	}{
		{"OrchestrationV2ProviderThreadJson", `SELECT thread_id,payload_json,NULL FROM orchestration_v2_projection_provider_threads WHERE thread_id IN (SELECT value FROM json_each(?))`, []any{ids}},
		{"OrchestrationV2TurnItemJson", `SELECT i.thread_id,i.payload_json,p.provider_instance_id
         FROM orchestration_v2_projection_turn_items i INDEXED BY orchestration_v2_projection_turn_items_shell_pending_idx
         LEFT JOIN orchestration_v2_projection_provider_threads p ON p.provider_thread_id=i.provider_thread_id
         LEFT JOIN orchestration_v2_projection_runs r ON r.run_id=i.run_id
         WHERE i.type IN ('command_execution','dynamic_tool','subagent') AND i.status NOT IN ('completed','interrupted','failed','cancelled')
         AND (i.run_id IS NULL OR r.status<>'rolled_back') AND i.thread_id IN (SELECT value FROM json_each(?))
         UNION ALL SELECT thread_id,payload_json,NULL FROM orchestration_v2_projection_turn_items WHERE run_id IN (SELECT value FROM json_each(?))
         AND type IN ('file_change','file_search','web_search','compaction') AND status IN ('running','waiting')`, []any{ids, jsonValue(active)}},
	} {
		rows, err := tx.Query(read.query, read.args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			var raw []byte
			var owner sql.NullString
			if err = rows.Scan(&id, &raw, &owner); err != nil {
				break
			}
			v, _ := decodeStoredJSON(read.schema, raw).(object)
			if v == nil {
				err = &projectionSchemaError{read.schema, raw}
				break
			}
			if g := groups[id]; g != nil {
				if read.schema == "OrchestrationV2ProviderThreadJson" {
					g.providers = append(g.providers, v)
				} else {
					if owner.Valid {
						v["owningProviderInstanceId"] = owner.String
					}
					g.items = append(g.items, v)
				}
			}
		}
		if err == nil {
			err = rows.Err()
		}
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return groups, nil
}

func (w *shellWork) apply(t object) {
	history := []string{}
	owners := make([]object, 0, len(w.providers))
	t["goal"] = nil
	for _, p := range w.providers {
		if p["appThreadId"] == t["id"] && p["ownerNodeId"] == nil {
			owners = append(owners, p)
		}
		if p["id"] == t["activeProviderThreadId"] {
			t["goal"] = p["goal"]
		}
	}
	if len(owners) > 1 {
		order := collate.New(language.AmericanEnglish)
		slices.SortStableFunc(owners, func(a, b object) int {
			ta, _ := legacyTime(rawString(a, "createdAt"))
			tb, _ := legacyTime(rawString(b, "createdAt"))
			if ta < tb {
				return -1
			}
			if ta > tb {
				return 1
			}
			return order.CompareString(rawString(a, "id"), rawString(b, "id"))
		})
	}
	for _, p := range owners {
		v := rawString(p, "providerInstanceId")
		if !slices.Contains(history, v) {
			history = append(history, v)
		}
	}
	t["providerInstanceHistory"] = history
	t["pendingBackgroundTasks"] = w.pending(t)
	if count := w.runningSubagents(t); count > 0 {
		t["runningSubagentCount"] = count
	}
	t["blockedOnThreadWait"] = t["_activeStatus"] == "running" && w.waitOnly(rawString(t, "activeRunId"))
}

var waitToolPrefix = regexp.MustCompile(`(?i)^(?:t3[-_]code[-_]direct|t3-code|t3_code|t3code)(?:[.:/]|\s*·\s*)|^(?:mcp[-_]{1,2})?t3[-_ ]?code(?:__|[-_.:/ ])`)
var toolCompletion = regexp.MustCompile(`(?i)\s+(?:complete|completed)$`)

func shellWaitTool(name string) string {
	name = toolCompletion.ReplaceAllString(strings.Trim(name, jsWhitespace), "")
	if strings.HasPrefix(strings.ToLower(name), "mcp__") {
		server, tool, ok := strings.Cut(name[5:], "__")
		switch strings.ToLower(server) {
		case "t3-code", "t3_code", "t3code", "t3-code-direct", "t3_code_direct":
			if ok {
				return tool
			}
		}
		return ""
	}
	if strings.HasPrefix(strings.ToLower(name), "t3-code-") {
		for _, tool := range []string{"delegate_task", "t3_thread_wait"} {
			if strings.HasSuffix(name, "_"+tool) {
				return tool
			}
		}
	}
	return waitToolPrefix.ReplaceAllString(name, "")
}

func (w *shellWork) waitOnly(run string) bool {
	wait := false
	for _, v := range w.items {
		if v["runId"] != run || v["status"] != "running" && v["status"] != "waiting" || v["type"] == "subagent" && v["origin"] == "app_owned" {
			continue
		}
		if v["type"] != "dynamic_tool" {
			return false
		}
		name := shellWaitTool(rawString(v, "toolName"))
		if name != "t3_thread_wait" && !(name == "delegate_task" && asObject(v["input"])["mode"] == "wait") {
			return false
		}
		wait = true
	}
	return wait
}

// The panel counts children during an active turn, even when the background list is hidden.
func (w *shellWork) runningSubagents(t object) int {
	if t["status"] == "rolled_back" {
		return 0
	}
	children := map[string]string{}
	add := func(task object) {
		id := rawString(task, "taskId")
		if task["kind"] == "subagent" && id != "" && children[id] == "" {
			children[id] = rawString(task, "childThreadId")
		}
	}
	for _, p := range w.providers {
		if active := t["activeProviderThreadId"]; active != nil && active != p["id"] {
			continue
		}
		for _, v := range arrayField(p, "pendingBackgroundTasks") {
			add(asObject(v))
		}
	}
	for _, v := range w.items {
		if v["type"] == "subagent" {
			add(shellItemTask(v))
		}
	}
	seen := map[string]bool{}
	count := 0
	for _, child := range children {
		if child == "" || !seen[child] {
			count++
			seen[child] = true
		}
	}
	return count
}

func (w *shellWork) pending(t object) []object {
	tasks := []object{}
	if t["activeRunId"] != nil {
		return tasks
	}
	seen := map[string]int{}
	add := func(v object, replace bool) {
		key := rawString(v, "taskId")
		if key == "" {
			return
		}
		if i, ok := seen[key]; ok {
			if replace {
				tasks[i] = v
			}
			return
		}
		seen[key] = len(tasks)
		tasks = append(tasks, v)
	}
	if t["latestRunId"] != nil {
		switch t["status"] {
		case "completed", "cancelled", "failed", "interrupted", "waiting":
		default:
			return tasks
		}
		for _, p := range w.providers {
			if active := t["activeProviderThreadId"]; active != nil && active != p["id"] {
				continue
			}
			for _, entry := range arrayField(p, "pendingBackgroundTasks") {
				task := maps.Clone(asObject(entry))
				if desc := strings.Trim(rawString(task, "description"), jsWhitespace); desc != "" {
					task["description"] = desc
				} else {
					delete(task, "description")
				}
				if task["kind"] == "subagent" {
					task["providerInstanceId"] = p["providerInstanceId"]
				}
				add(task, false)
			}
		}
		for _, v := range w.items {
			if task := shellItemTask(v); task != nil {
				add(task, false)
			}
		}
	}
	for _, entry := range arrayField(t, "pullRequests") {
		pr := asObject(entry)
		watch := asObject(pr["watch"])
		if watch == nil || pr["source"] == "stack-dismissed" {
			continue
		}
		key := fmt.Sprintf("%s/%s#%v", strings.ToLower(rawString(pr, "host")), strings.ToLower(rawString(pr, "repository")), pr["number"])
		task := object{"kind": "monitor", "taskId": "pull-request-watch:" + key, "description": fmt.Sprintf("Watching pull request #%v", pr["number"])}
		if watch["checksPending"] != false || watch["until"] == "merged" || asObject(pr["snapshot"])["state"] == "merged" {
			task["awaited"] = true
		}
		add(task, true)
	}
	children := map[string]bool{}
	return slices.DeleteFunc(tasks, func(v object) bool {
		id := rawString(v, "childThreadId")
		if v["kind"] != "subagent" || id == "" {
			return false
		}
		exists := children[id]
		children[id] = true
		return exists
	})
}

func shellItemTask(v object) object {
	switch v["status"] {
	case "pending", "running", "waiting":
	default:
		return nil
	}
	id := rawString(asObject(v["nativeItemRef"]), "nativeId")
	if id == "" {
		id = rawString(v, "id")
	}
	task := object{"taskId": id}
	var fallback string
	switch v["type"] {
	case "subagent":
		task["kind"] = "subagent"
		fallback = "prompt"
		if v["owningProviderInstanceId"] != nil {
			task["providerInstanceId"] = v["owningProviderInstanceId"]
		}
		if v["childThreadId"] != nil {
			task["childThreadId"] = v["childThreadId"]
		}
	case "command_execution":
		task["kind"] = "command"
		fallback = "input"
		if v["monitor"] == true {
			task["kind"] = "monitor"
		}
	case "dynamic_tool":
		if asObject(v["input"])["persistent"] == true {
			return nil
		}
		task["kind"] = "background_task"
		fallback = "toolName"
	default:
		return nil
	}
	desc := strings.Trim(rawString(v, "title"), jsWhitespace)
	if desc == "" {
		desc = strings.Trim(rawString(v, fallback), jsWhitespace)
	}
	if desc != "" {
		task["description"] = desc
	}
	return task
}
