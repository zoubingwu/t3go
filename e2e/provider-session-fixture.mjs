import capabilities from "./fixtures/codex-capabilities-0113.json" with { type: "json" };
import { at } from "./thread-fixture.mjs";

export function bindSession(db, threadId, id, status, canSwitch) {
  const caps = {
    ...capabilities,
    sessions: {
      ...capabilities.sessions,
      supportsRuntimeModeSwitchInSession: canSwitch,
    },
  };
  const session = {
    id,
    driver: "codex",
    providerInstanceId: "codex",
    status,
    cwd: "/fixture",
    model: null,
    capabilities: caps,
    createdAt: at,
    updatedAt: at,
    lastError: null,
  };
  db.prepare(
    "INSERT INTO orchestration_v2_projection_provider_sessions(provider_session_id,thread_id,provider,driver,provider_instance_id,status,updated_at,payload_json) VALUES(?,?,'codex','codex','codex',?,?,?)",
  ).run(id, threadId, status, at, JSON.stringify(session));
  db.prepare(
    "INSERT INTO orchestration_v2_projection_provider_session_bindings VALUES(?,?)",
  ).run(id, threadId);
}
