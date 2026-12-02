package server

import (
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"strings"
)

const backgroundDetachRefusal = "The current session is still running background agents or commands, and this change would end them. Wait for them to finish, or press Stop, then try again."

const boundSessionsSQL = `SELECT s.payload_json FROM orchestration_v2_projection_provider_session_bindings b JOIN orchestration_v2_projection_provider_sessions s ON s.provider_session_id=b.provider_session_id WHERE b.thread_id=? ORDER BY s.updated_at,s.provider_session_id`

type providerCommand struct {
	server *Server
	apply  *providerEffect
}

func detachSession(p object, reason any, ts string) threadChange {
	payload := object{"providerSessionId": p["id"], "detachedAt": ts}
	if reason != nil {
		payload["reason"] = reason
	}
	return threadChange{"provider-session.detached", ts, payload, changeMeta(nil, nil, p["providerInstanceId"], p["driver"]), nil}
}

func (c sidebarCommand) configureThread(tx *sql.Tx, t, input object, ts string) ([]threadChange, string, error) {
	field, event := "interactionMode", "thread.interaction-mode-updated"
	var detaches []threadChange
	if c.op != "thread.interaction-mode.set" {
		sessions, err := storedObjects(tx, "OrchestrationV2ProviderSessionJson", boundSessionsSQL, c.thread)
		if err != nil {
			if c.op == "provider-session.detach" {
				return nil, "", err
			}
			return nil, "", c.providerReadError(err, true)
		}
		switch c.op {
		case "provider-session.detach":
			session := recordWithField(sessions, "id", input["providerSessionId"])
			if session == nil {
				return nil, "Provider session " + rawString(input, "providerSessionId") + " does not belong to thread " + c.thread + ".", nil
			}
			return []threadChange{detachSession(session, input["reason"], ts)}, "", nil
		case "thread.runtime-mode.set":
			field, event = "runtimeMode", "thread.runtime-mode-updated"
			for _, s := range sessions {
				if liveSession(s) && asObject(asObject(s["capabilities"])["sessions"])["supportsRuntimeModeSwitchInSession"] != true {
					detaches = append(detaches, detachSession(s, "Runtime mode changed.", ts))
				}
			}
		default:
			field, event = "modelSelection", "thread.model-selection-updated"
			target := asObject(input[field])
			if c.op == "provider.switch" || t["providerInstanceId"] != target["instanceId"] {
				event = "thread.provider-switched"
			}
			detaches, err = c.switchModel(tx, t, target, sessions, ts)
			if err != nil {
				return nil, "", err
			}
			t["providerInstanceId"] = target["instanceId"]
		}
	}
	if len(detaches) > 0 {
		// Only a live runtime can report background work. A released session may still
		// have old work recorded in its projection.
		if c.provider.server.detachingBackgroundWork(c.thread, detaches) {
			return nil, backgroundDetachRefusal, nil
		}
	}
	t[field], t["updatedAt"] = input[field], ts
	change := threadChange{event, ts, t, changeMeta(nil, nil, t["providerInstanceId"], nil), t}
	return append([]threadChange{change}, detaches...), "", nil
}

func liveSession(s object) bool { return s["status"] != "stopped" && s["status"] != "error" }

func (c sidebarCommand) providerReadError(err error, collection bool) error {
	var schema *projectionSchemaError
	if !errors.As(err, &schema) {
		return err
	}

	detail := schema.detail()
	msg := "Failed to read orchestration projection for thread " + c.thread + "."
	read := namedCause("ProjectionStoreReadError", msg, namedCause("SchemaError", detail, nil))
	if collection {
		read = namedCause("ProjectionStoreReadError", msg, read)
	}
	return c.failure(c.dispatchCause(read), detail)
}

type selectionProvider struct {
	driver, key string
	enabled     bool
}

func configuredProvider(settings object, id string) selectionProvider {
	instance := asObject(asObject(settings["providerInstances"])[id])
	driver := rawString(instance, "driver")
	if driver == "" {
		driver = id
	}
	switch driver {
	case "codex", "claudeAgent", "cursor", "grok", "fx", "kiro", "muse", "pi", "opencode", "antigravity":
	case "acpRegistry":
		if instance == nil {
			return selectionProvider{}
		}
	default:
		return selectionProvider{}
	}
	config := asObject(instance["config"])
	enabled := providerConfigEnabled(instance, driver)
	for _, v := range asObject(settings[projectOverrides]) {
		if asObject(asObject(asObject(v)["providerInstances"])[id])["enabled"] == true {
			enabled = true
			break
		}
	}
	key := id
	if driver == "codex" || driver == "claudeAgent" {
		home := strings.TrimSpace(rawString(config, "homePath"))
		if home != "" {
			home = expandHome(home)
		} else if driver == "codex" {
			home = expandHome("~/.codex")
		} else {
			home = strings.Trim(claudeConfigEnvironment(instance), jsWhitespace)
			if home == "" {
				home = expandHome("~/.claude")
			}
		}
		key = absDir(home)
		if driver == "claudeAgent" {
			if real, err := filepath.EvalSymlinks(key); err == nil {
				key = real
			}
		}
	}
	return selectionProvider{driver, key, enabled}
}

func providerConfigEnabled(instance object, driver string) bool {
	enabled, has := instance["enabled"].(bool)
	nested, hasNested := asObject(instance["config"])["enabled"].(bool)
	if has && !enabled || hasNested && !nested {
		return false
	}
	return has || hasNested || !slices.Contains([]string{"cursor", "grok", "fx", "kiro", "muse", "pi", "opencode", "antigravity"}, driver)
}

func (c sidebarCommand) selectionRefusal(detail string) error {
	inner := object{"name": "ProviderSwitchPlanError", "message": "", "cause": detail}
	return c.failure(c.dispatchCause(namedCause("ProviderSwitchPlanError", "", inner)), detail)
}

func (c sidebarCommand) switchModel(tx *sql.Tx, t, target object, sessions []object, ts string) ([]threadChange, error) {
	current := asObject(t["modelSelection"])
	previous, id := rawString(current, "instanceId"), rawString(target, "instanceId")
	threads, err := storedObjects(tx, "OrchestrationV2ProviderThreadJson", `SELECT payload_json FROM orchestration_v2_projection_provider_threads WHERE provider_thread_id=? OR provider_thread_id=(SELECT provider_thread_id FROM orchestration_v2_projection_provider_threads WHERE thread_id=? AND owner_node_id IS NULL AND provider_instance_id=? ORDER BY updated_at DESC,provider_thread_id LIMIT 1) ORDER BY updated_at,provider_thread_id`, t["activeProviderThreadId"], c.thread, id)
	if err != nil {
		return nil, c.providerReadError(err, true)
	}
	settings, err := readSettingsData(c.provider.server.settingsPath())
	if err != nil {
		return nil, err
	}
	from, to := configuredProvider(settings, previous), configuredProvider(settings, id)
	if to.driver == "" {
		detail := "No orchestration provider adapter is registered for " + id + "."
		return nil, c.failure(namedCause("OrchestratorProviderAdapterError", "Provider adapter failed while dispatching orchestration command "+c.id+".", namedCause("ProviderAdapterRegistryLookupError", detail, nil)), detail)
	}
	if !to.enabled {
		return nil, c.selectionRefusal("The target provider instance is unavailable.")
	}
	var live, latest object
	for _, s := range sessions {
		if s["providerInstanceId"] != previous {
			continue
		}
		if latest == nil || rawString(s, "updatedAt") > rawString(latest, "updatedAt") {
			latest = s
		}
		if liveSession(s) && (live == nil || rawString(s, "updatedAt") > rawString(live, "updatedAt")) {
			live = s
		}
	}
	active := recordWithField(threads, "id", t["activeProviderThreadId"])
	continuing := live != nil || active["providerInstanceId"] == previous && active["nativeThreadRef"] != nil
	handoff := !continuing || from.driver != to.driver || from.key != to.key
	if !handoff && previous == id && current["model"] != target["model"] && slices.Contains([]string{"grok", "fx", "kiro", "antigravity", "acpRegistry"}, to.driver) {
		session := live
		if session == nil {
			session = latest
		}
		if session != nil && asObject(asObject(session["capabilities"])["sessions"])["supportsModelSwitchInSession"] != true {
			return nil, c.selectionRefusal("The active ACP session does not expose a model-switch capability.")
		}
	}
	var changes []threadChange
	for _, s := range sessions {
		if liveSession(s) && (handoff && s["providerInstanceId"] != id || !handoff && previous != id && s["id"] == live["id"]) {
			changes = append(changes, detachSession(s, "Provider or model selection changed.", ts))
		}
	}
	if previous != id || len(changes) > 0 {
		runs, err := storedObjects(tx, "OrchestrationV2RunJson", taskRunsSQL, c.thread)
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(runs, func(r object) bool { return r["status"] != "queued" && activeRun(r) }) {
			detail := "Thread " + c.thread + " has an active turn. Wait for it to finish, then retry the provider selection change."
			return nil, c.failure(namedCause("OrchestratorProviderSelectionBusyError", detail, nil), detail)
		}
	} else if c.op == "thread.model-selection.set" {
		run, provider, err := runningModelTarget(tx, c.thread)
		if err != nil {
			return nil, c.providerReadError(err, false)
		}
		if c.provider.server.liveModelTarget(c.thread, run, provider) != nil {
			c.provider.apply = &providerEffect{Type: "provider-session.apply-model-selection", Session: rawString(provider, "providerSessionId"), Thread: rawString(provider, "id"), Model: target}
		}
	}
	return changes, nil
}
