package server

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

func normalizeScheduleSaveInput(input object) {
	omitNull := func(m object, fields ...string) {
		for _, field := range fields {
			if m[field] == nil {
				delete(m, field)
			}
		}
	}
	schedule := asObject(input["schedule"])
	omitNull(schedule, "weekdays", "signature", "dedupe", "filters", "maxDeliveryAgeMinutes")
	omitNull(asObject(schedule["dedupe"]), "replayKey", "coalesceKey", "coalesceWindowSeconds")
	omitNull(asObject(schedule["signature"]), "secret", "secretRef")
	omitNull(asObject(input["workspaceStrategy"]), "branch", "repositories", "startFromOrigin")
	omitNull(asObject(input["modelSelection"]), "options")
}

func sameTaskSchedule(a, b object) bool {
	if a["type"] != b["type"] {
		return false
	}
	switch a["type"] {
	case "interval":
		return a["everyMs"] == b["everyMs"]
	case "once":
		x, _ := legacyTime(rawString(a, "runAt"))
		y, _ := legacyTime(rawString(b, "runAt"))
		return x == y
	case "fixed_time":
		days := func(v object) uint8 {
			var mask uint8
			for _, d := range arrayField(v, "weekdays") {
				mask |= 1 << int(d.(float64))
			}
			if mask == 0 {
				return 127
			}
			return mask
		}
		return strings.TrimLeft(rawString(a, "timeOfDay"), "0") == strings.TrimLeft(rawString(b, "timeOfDay"), "0") && days(a) == days(b)
	default:
		return true
	}
}

func taskDestination(input, existing object) (string, any) {
	mode := rawString(input, "threadMode")
	if mode == "" {
		mode = rawString(existing, "threadMode")
		if mode == "" {
			mode = "new_thread"
		}
		if mode == "new_thread" && input["threadId"] != nil {
			mode = "continue"
		}
	}
	thread := input["threadId"]
	if thread == nil && input["unbindThread"] != true {
		thread = existing["threadId"]
	}
	if mode == "new_thread" || (existing != nil && existing["projectId"] != input["projectId"] && thread == existing["threadId"]) {
		thread = nil
	}
	return mode, thread
}

func checkTaskDestination(tx *sql.Tx, id, thread, project string) error {
	t, err := threadRow(tx, thread)
	switch {
	case errors.Is(err, sql.ErrNoRows), err == nil && t["deletedAt"] != nil:
		return scheduledTaskError(id, "That thread no longer exists.", nil)
	case err != nil:
		return scheduledTaskError(id, "Could not read the destination thread.", sqliteReadFailure(err))
	case t["archivedAt"] != nil:
		return scheduledTaskError(id, "That thread is archived. Unarchive it or pick another destination.", nil)
	case t["projectId"] != project:
		return scheduledTaskError(id, "That thread belongs to a different project.", nil)
	default:
		return nil
	}
}

func (s *Server) scheduledTaskWorkspace(ctx context.Context, project string, workspace object) object {
	if workspace["type"] != "worktree" {
		return workspace
	}
	var root string
	if s.exportReaders.QueryRowContext(ctx, "SELECT workspace_root FROM projection_projects WHERE project_id=? AND deleted_at IS NULL", project).Scan(&root) != nil {
		return workspace
	}
	if scratch, err := s.scratchRoot(); err == nil && filepath.Clean(root) == filepath.Clean(scratch) {
		return object{"type": "root"}
	}
	probe := gitRun(ctx, root, 10*time.Second, "rev-parse", "--git-dir")
	if probe.code != 0 && strings.Contains(probe.stderr, "not a git repository") {
		return object{"type": "root"}
	}
	return workspace
}

func (s *Server) consumeTaskSecret(ref, project string) (string, error) {
	key, ok := strings.CutPrefix(ref, "secret-ref:")
	if !ok || len(key) != 32 || strings.Trim(key, "0123456789abcdef") != "" {
		return "", errors.New("That secretRef is not valid.")
	}
	path := filepath.Join(s.dir, "secrets", "secret-request-"+key+".bin")
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", errors.New("Could not read the secret.")
	}
	var record struct {
		Project *string  `json:"projectId"`
		Value   *string  `json:"value"`
		SavedAt *float64 `json:"savedAt"`
	}
	if json.Unmarshal(data, &record) != nil || record.Project == nil || *record.Project != project || record.Value == nil || record.SavedAt == nil {
		return "", errors.New("That secretRef was already used or does not exist. Ask the user again with request_secret.")
	}
	if float64(time.Now().UnixMilli())-*record.SavedAt > float64((24 * time.Hour).Milliseconds()) {
		_ = os.Remove(path)
		return "", errors.New("That secretRef expired. Ask the user again with request_secret.")
	}
	if os.Remove(path) != nil {
		return "", errors.New("Could not use that secretRef. Try again.")
	}
	return *record.Value, nil
}

func (s *Server) taskWebhookSettings(input, prev object, id string, token, secret *string) (object, *string, *string, error) {
	schedule := asObject(input["schedule"])
	stored := object{"type": "webhook", "signature": nil, "maxDeliveryAgeMinutes": schedule["maxDeliveryAgeMinutes"]}
	for _, key := range []string{"dedupe", "filters"} {
		v := schedule[key]
		if v == nil {
			v = prev[key]
		}
		if v != nil && (key != "filters" || len(v.([]any)) > 0) {
			stored[key] = v
		}
	}
	if token == nil {
		v := base64.RawURLEncoding.EncodeToString(peerRandom(32))
		token = &v
	}
	signature := asObject(schedule["signature"])
	if signature == nil {
		return stored, token, nil, nil
	}
	stored["signature"] = object{"header": strings.ToLower(rawString(signature, "header")), "prefix": signature["prefix"], "encoding": signature["encoding"]}
	if ref := rawString(signature, "secretRef"); ref != "" {
		v, err := s.consumeTaskSecret(ref, rawString(input, "projectId"))
		if err == nil {
			secret = &v
		} else if input["commandId"] == nil || secret == nil {
			return nil, nil, nil, scheduledTaskError(id, err.Error(), nil)
		}
	} else if v, ok := signature["secret"].(string); ok {
		secret = &v
	}
	if secret == nil {
		return nil, nil, nil, scheduledTaskError(id, "A webhook signature check needs a signing secret.", nil)
	}
	return stored, token, secret, nil
}

const taskSettingsInsert = `INSERT INTO scheduled_tasks(task_id,title,prompt,enabled,schedule_json,project_id,
	thread_id,thread_mode,workspace_strategy_json,model_selection_json,runtime_mode,interaction_mode,
	created_by,creation_source,created_at,updated_at,next_run_at,last_run_status,run_count,webhook_token,webhook_secret,gate_script)
	VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,'never',0,?,?,?) ON CONFLICT(task_id) DO UPDATE SET
	gate_script=excluded.gate_script,title=excluded.title,prompt=excluded.prompt,enabled=excluded.enabled,schedule_json=excluded.schedule_json,
	project_id=excluded.project_id,thread_id=excluded.thread_id,thread_mode=excluded.thread_mode,
	workspace_strategy_json=excluded.workspace_strategy_json,model_selection_json=excluded.model_selection_json,
	runtime_mode=excluded.runtime_mode,interaction_mode=excluded.interaction_mode,creation_source=excluded.creation_source,
	updated_at=excluded.updated_at,next_run_at=excluded.next_run_at,webhook_token=excluded.webhook_token,
	webhook_secret=excluded.webhook_secret`

func (s *Server) saveScheduledTask(ctx context.Context, input object, canRunShell bool) (object, error) {
	id := rawString(input, "id")
	schedule := asObject(input["schedule"])
	enabled := input["enabled"] == true
	if enabled && schedule["type"] == "webhook" && s.policy != nil && asObject(s.policy.data["limits"])["webhookTasks"] == false {
		return nil, scheduledTaskError(id, s.policy.refuse("webhook tasks", "").Error(), nil)
	}
	if id == "" {
		suffix := rawString(input, "commandId")
		if suffix == "" {
			suffix = uuid.NewString()
		}
		id = "scheduled-task:" + suffix
	}
	if schedule["type"] == "once" {
		text := rawString(schedule, "runAt")
		ms, _ := legacyTime(text)
		schedule = object{"type": "once", "runAt": iso(time.UnixMilli(ms))}
	}
	project := rawString(input, "projectId")
	workspace := s.scheduledTaskWorkspace(ctx, project, asObject(input["workspaceStrategy"]))
	tx, err := s.db.BeginTx(ctx, nil)
	fail := func(err error) error {
		return scheduledTaskError(id, "Could not save schedule task.", sqliteFailure(err))
	}
	if err != nil {
		return nil, fail(err)
	}
	defer tx.Rollback()
	relay := s.webhookRelayBase()
	existing, err := s.scanScheduledTask(tx.QueryRowContext(ctx, scheduledTaskSelect+" WHERE task_id=?", id), relay)
	var invalid *scheduledTaskDecodeError
	if errors.As(err, &invalid) {
		return nil, err
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, scheduledTaskError(id, "Could not load schedule task.", sqliteReadFailure(err))
	}
	gate, ok := input["gateScript"]
	if !ok {
		gate = existing["gateScript"]
	}
	// An edit can redirect a retained script to a different workspace or schedule.
	if gate != nil || existing["gateScript"] != nil && !canRunShell {
		if reason := s.gateDenial(canRunShell); reason != "" {
			return nil, scheduledTaskError(id, reason, nil)
		}
	}
	mode, thread := taskDestination(input, existing)
	if thread != nil && thread != existing["threadId"] {
		if err := checkTaskDestination(tx, id, thread.(string), project); err != nil {
			return nil, err
		}
	}
	if enabled {
		if reason := s.scheduledModeDenial(rawString(input, "runtimeMode"), thread); reason != "" {
			return nil, scheduledTaskError(id, reason, nil)
		}
	}
	var token, secret *string
	prev := asObject(existing["schedule"])
	if schedule["type"] == "webhook" {
		if existing != nil {
			if err := tx.QueryRowContext(ctx, "SELECT webhook_token,webhook_secret FROM scheduled_tasks WHERE task_id=?", id).Scan(&token, &secret); err != nil {
				return nil, fail(err)
			}
		}
		schedule, token, secret, err = s.taskWebhookSettings(input, prev, id, token, secret)
		if err != nil {
			return nil, err
		}
	}
	at := time.Now()
	var next any
	if existing != nil && existing["enabled"] == enabled && sameTaskSchedule(prev, schedule) {
		next = existing["nextRunAt"]
	} else if enabled {
		due := nextScheduledTaskTime(schedule, at)
		if due == nil && schedule["type"] == "once" {
			return nil, scheduledTaskError(id, "The run time has passed. Pick a time in the future.", nil)
		}
		next = due
	}
	if existing == nil && input["requireExisting"] == true {
		return nil, scheduledTaskError(id, "Schedule task not found.", nil)
	}
	actor := rawString(input, "createdBy")
	if actor == "" {
		actor = "user"
	}
	source := rawString(input, "creationSource")
	if source == "" {
		source = "web"
	}
	updated := iso(at)
	_, err = tx.ExecContext(ctx, taskSettingsInsert, id, input["title"], input["prompt"], enabled, jsJSON(schedule), project, thread, mode, jsJSON(workspace), jsJSON(input["modelSelection"]), input["runtimeMode"], input["interactionMode"], actor, source, updated, updated, next, token, secret, gate)
	if err != nil {
		return nil, fail(err)
	}
	task, err := s.scanScheduledTask(tx.QueryRowContext(ctx, scheduledTaskSelect+" WHERE task_id=?", id), relay)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fail(err)
	}
	s.notify("scheduledTasks")
	return object{"task": task}, nil
}

func validTaskOnce(s string) bool {
	m := checkTimestampParts.FindStringSubmatch(s)
	if m == nil || strings.ContainsAny(s, "tz") || strings.HasPrefix(m[2], "24:") || (m[3] == "" && m[4] != "") {
		return false
	}
	parts := isoDateInput.FindStringSubmatch(s)
	ms, ok := isoDateMillis(parts)
	if !ok {
		return false
	}
	y, _ := strconv.Atoi(parts[1])
	month, _ := strconv.Atoi(parts[2])
	day, _ := strconv.Atoi(parts[3])
	year := time.UnixMilli(ms).UTC().Year()
	return year >= 0 && year <= 9999 && time.Date(y, time.Month(month), day, 0, 0, 0, 0, time.UTC).Day() == day
}
