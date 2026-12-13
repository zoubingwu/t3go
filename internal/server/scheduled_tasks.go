package server

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const scheduledTaskSelect = `SELECT json_object(
	'id', task_id, 'title', title, 'gateScript',gate_script, 'prompt', prompt, 'enabled', enabled,
	'projectId', project_id, 'threadId', thread_id, 'threadMode', thread_mode,
	'runtimeMode', runtime_mode, 'interactionMode', interaction_mode, 'createdBy', created_by,
	'creationSource', creation_source, 'createdAt', created_at, 'updatedAt', updated_at,
	'nextRunAt', next_run_at, 'lastRunAt', last_run_at, 'lastRunStatus', last_run_status,
	'lastRunError', last_run_error, 'runCount', run_count
), schedule_json, workspace_strategy_json, model_selection_json, webhook_token, webhook_secret IS NOT NULL
FROM scheduled_tasks`

var webhookEndpointKey = regexp.MustCompile("^[0-9a-f]{16}$")

func (s *Server) webhookRelayBase() string {
	dir := filepath.Join(s.dir, "secrets")
	relay, err := os.ReadFile(filepath.Join(dir, "cloud-relay-url.bin"))
	if err != nil || len(strings.TrimRight(string(relay), "/")) == 0 {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(dir, "cloud-endpoint-runtime-config.bin"))
	if err != nil {
		return ""
	}
	config := asObject(decodeStoredJSON("RelayManagedEndpointRuntimeConfig", raw))
	parts := strings.Split(rawString(config, "tunnelName"), "-")
	key := parts[len(parts)-1]
	if !webhookEndpointKey.MatchString(key) {
		return ""
	}
	return strings.TrimRight(string(relay), "/") + "/v1/hooks/" + key
}

type scheduledTaskDecodeError struct {
	id, message string
}

func (e *scheduledTaskDecodeError) Error() string { return "Could not decode schedule task row." }
func (e *scheduledTaskDecodeError) failure() object {
	failure := object{"_tag": "ScheduledTaskError", "message": e.Error(), "cause": namedCause("SchemaError", e.message, nil)}
	if strings.TrimSpace(e.id) != "" {
		failure["taskId"] = strings.TrimSpace(e.id)
	}
	return object{"_tag": "Fail", "error": failure}
}

func (s *Server) scanScheduledTask(row interface{ Scan(...any) error }, relay string) (object, error) {
	var raw, schedule, workspace, model []byte
	var token *string
	var secret bool
	if err := row.Scan(&raw, &schedule, &workspace, &model, &token, &secret); err != nil {
		return nil, err
	}
	var task object
	if err := json.Unmarshal(raw, &task); err != nil {
		return nil, err
	}
	if task["gateScript"] == nil {
		delete(task, "gateScript")
	}
	id := rawString(task, "id")
	shape := storageContracts.Roots["ScheduledTask"]
	for _, field := range []struct {
		name string
		raw  []byte
	}{{"schedule", schedule}, {"workspaceStrategy", workspace}, {"modelSelection", model}} {
		var v any
		if json.Unmarshal(field.raw, &v) != nil {
			return nil, &scheduledTaskDecodeError{id, "Expected a valid JSON string"}
		}
		fieldShape := storageContracts.Nodes[shape].Fields[field.name]
		value, ok := decodeStoredShape(fieldShape, v, "")
		if !ok {
			return nil, &scheduledTaskDecodeError{id, settingShapeError(fieldShape, v, "").Error()}
		}
		if field.name == "schedule" {
			schedule := asObject(value)
			if schedule["type"] == "once" && !validTaskOnce(rawString(schedule, "runAt")) {
				return nil, &scheduledTaskDecodeError{id, "Expected an ISO date and time with an offset.\n  at [\"runAt\"]"}
			}
		}
		task[field.name] = value
	}
	task["enabled"] = task["enabled"] == float64(1)
	if asObject(task["schedule"])["type"] == "webhook" {
		if token != nil {
			path := "/" + githubURIComponent(id) + "/" + *token
			endpoint := object{"path": "/api/hooks" + path, "url": nil, "hasSecret": secret}
			if relay != "" {
				endpoint["url"] = relay + path
			}
			task["webhook"] = endpoint
		}
		if s.policy != nil && asObject(s.policy.data["limits"])["webhookTasks"] == false {
			task["blockedByPolicy"] = s.policy.refuse("webhook tasks", "").Error()
		}
	}
	value, ok := decodeStoredShape(shape, task, "")
	if !ok {
		return nil, &scheduledTaskDecodeError{id, settingShapeError(shape, task, "").Error()}
	}
	return asObject(value), nil
}

func (s *Server) scheduledTask(ctx context.Context, id string) (object, error) {
	row := s.exportReaders.QueryRowContext(ctx, scheduledTaskSelect+" WHERE task_id = ?", id)
	task, err := s.scanScheduledTask(row, s.webhookRelayBase())
	if errors.Is(err, sql.ErrNoRows) {
		return nil, scheduledTaskError(id, "Schedule task not found.", nil)
	}
	var invalid *scheduledTaskDecodeError
	if err != nil && !errors.As(err, &invalid) {
		return nil, scheduledTaskError(id, "Could not load schedule task.", sqliteReadFailure(err))
	}
	return task, err
}

func (s *Server) deleteScheduledTask(ctx context.Context, id string) (object, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, scheduledTaskError(id, "Could not delete schedule task.", sqliteFailure(err))
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "DELETE FROM scheduled_task_webhook_deliveries WHERE task_id=?", id); err != nil {
		return nil, scheduledTaskError(id, "Could not delete schedule task.", sqliteFailure(err))
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM scheduled_tasks WHERE task_id=?", id); err != nil {
		return nil, scheduledTaskError(id, "Could not delete schedule task.", sqliteFailure(err))
	}
	if err := tx.Commit(); err != nil {
		return nil, scheduledTaskError(id, "Could not delete schedule task.", sqliteFailure(err))
	}
	s.notify("scheduledTasks")
	return object{"id": id}, nil
}

func (s *Server) rotateScheduledWebhook(ctx context.Context, id string) (object, error) {
	task, err := s.scheduledTask(ctx, id)
	if err != nil {
		return nil, err
	}
	if asObject(task["schedule"])["type"] != "webhook" {
		return nil, scheduledTaskError(id, "Only webhook tasks have a URL token.", nil)
	}
	token := base64.RawURLEncoding.EncodeToString(peerRandom(32))
	var updated string
	err = s.db.QueryRowContext(ctx, "UPDATE scheduled_tasks SET webhook_token=?,updated_at=? WHERE task_id=? AND created_at=? RETURNING task_id", token, now(), id, task["createdAt"]).Scan(&updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, scheduledTaskError(id, "Schedule task was deleted or replaced.", nil)
	}
	if err != nil {
		return nil, scheduledTaskError(id, "Could not rotate webhook token.", sqliteFailure(err))
	}
	s.notify("scheduledTasks")
	task, err = s.scheduledTask(ctx, id)
	return object{"task": task}, err
}

func scheduledTimeZone() string {
	zone := strings.TrimPrefix(os.Getenv("TZ"), ":")
	if zone == "" {
		path, _ := filepath.EvalSymlinks("/etc/localtime")
		_, zone, _ = strings.Cut(path, "/zoneinfo/")
		if zone == "" {
			raw, _ := os.ReadFile("/etc/timezone")
			zone = strings.TrimSpace(string(raw))
		}
	}
	if zone == "" || zone == "Etc/UTC" || zone == "Etc/GMT" {
		return "UTC"
	}
	if _, err := time.LoadLocation(zone); err != nil {
		return "UTC"
	}
	return zone
}

func (s *Server) scheduledTaskList(ctx context.Context) (object, error) {
	relay := s.webhookRelayBase()
	rows, err := s.exportReaders.QueryContext(ctx, scheduledTaskSelect+" ORDER BY created_at DESC, task_id ASC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	tasks := []object{}
	for rows.Next() {
		task, err := s.scanScheduledTask(rows, relay)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, task)
	}
	return object{"tasks": tasks, "timeZone": scheduledTimeZone()}, rows.Err()
}

func (c *socket) streamScheduledTasks(ctx context.Context, f rpcFrame, acks <-chan struct{}) {
	if !c.allowed(f.ID, "orchestration:read") {
		return
	}
	sub := &streamSubscription{topic: "scheduledTasks", wake: make(chan struct{}, 1)}
	c.mu.Lock()
	c.subs[sub] = struct{}{}
	c.mu.Unlock()
	defer func() { c.mu.Lock(); delete(c.subs, sub); c.mu.Unlock() }()
	for ctx.Err() == nil {
		value, err := c.scheduledTaskList(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			var cause object
			var invalid *scheduledTaskDecodeError
			if errors.As(err, &invalid) {
				cause = namedCause("ScheduledTaskError", invalid.Error(), namedCause("SchemaError", invalid.message, nil))
			} else {
				cause = sqliteReadFailure(err)
			}
			c.failError(f.ID, &rpcFailure{object{"_tag": "ScheduledTaskError", "message": "Could not list schedule tasks.", "cause": cause}})
			return
		}
		if c.write(object{"_tag": "Chunk", "requestId": f.ID, "values": []object{value}}) != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-acks:
		}
		select {
		case <-ctx.Done():
			return
		case <-sub.wake:
		}
	}
}
