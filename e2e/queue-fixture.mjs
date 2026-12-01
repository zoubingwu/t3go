import { at, runRow, thread } from "./thread-fixture.mjs";

export const set = (db, table, key, id, fields) => {
  const t = "orchestration_v2_projection_" + table;
  const p = JSON.parse(
    db.prepare("SELECT payload_json FROM " + t + " WHERE " + key + "=?").get(id).payload_json,
  );
  db.prepare("UPDATE " + t + " SET payload_json=? WHERE " + key + "=?").run(
    JSON.stringify({ ...p, ...fields }),
    id,
  );
};
export function addRun(db, tid, id, ordinal, status, patch = {}) {
  runRow(db, tid, id, ordinal, status, status === "running" ? at : null, null);
  set(db, "runs", "run_id", id, patch);
}
export function message(db, tid, run, extra = {}) {
  const m = {
    id: "msg" + run,
    threadId: tid,
    runId: run,
    nodeId: null,
    role: "user",
    createdBy: "user",
    creationSource: "web",
    attachments: [],
    streaming: false,
    text: "prompt " + run,
    createdAt: at,
    updatedAt: at,
    ...extra,
  };
  db.prepare(
    `INSERT INTO orchestration_v2_projection_messages(message_id,thread_id,run_id,role,streaming,created_at,updated_at,payload_json) VALUES(?,?,?,?,?,?,?,?)`,
  ).run(m.id, tid, run, m.role, Number(m.streaming), at, at, JSON.stringify(m));
}

export function seedActive(db, id, status) {
  thread(db, id);
  const pt = "pt-" + id,
    run = "active-" + id;
  addRun(db, id, run, 1, status, { providerThreadId: pt });
  message(db, id, run);
  set(db, "threads", "thread_id", id, { activeProviderThreadId: pt });
  db.prepare(
    "UPDATE orchestration_v2_projection_threads SET active_provider_thread_id=? WHERE thread_id=?",
  ).run(pt, id);
  if (id === "missing") return;
  const p = {
    id: pt,
    driver: "codex",
    providerInstanceId: "codex",
    providerSessionId: null,
    appThreadId: id,
    ownerNodeId: null,
    nativeThreadRef: null,
    nativeConversationHeadRef: null,
    status: "idle",
    firstRunOrdinal: 1,
    lastRunOrdinal: 1,
    handoffIds: [],
    forkedFrom: null,
    createdAt: at,
    updatedAt: at,
  };
  db.prepare(
    "INSERT INTO orchestration_v2_projection_provider_threads(provider_thread_id,thread_id,provider,provider_instance_id,driver,status,first_run_ordinal,last_run_ordinal,updated_at,payload_json) VALUES(?,?,'codex','codex','codex','idle',1,1,?,?)",
  ).run(pt, id, at, JSON.stringify(p));
}
