// Compare clean shutdown and process loss against the pinned release, including durable event batches.
import assert from "node:assert/strict";
import { mkdtemp, mkdir, rm } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { DatabaseSync } from "node:sqlite";
import { withServer, until, connect } from "./server-fixture.mjs";
import { addRun, message, seedActive, set } from "./queue-fixture.mjs";
import { at, thread, item } from "./thread-fixture.mjs";

const [official, native] = process.argv.slice(2);
const root = await mkdtemp(path.join(os.tmpdir(), "t3-runtime-recovery-"));
const tables = [
  "threads",
  "runs",
  "run_attempts",
  "nodes",
  "turn_items",
  "messages",
  "provider_turns",
  "runtime_requests",
];
const dbFile = (dir) => path.join(dir, "userdata/statev2.sqlite");
function offline(dir, fn) {
  const db = new DatabaseSync(dbFile(dir));
  try {
    return fn(db);
  } finally {
    db.close();
  }
}
function records(db, tid, run) {
  const att = {
    id: "attempt-" + run,
    runId: run,
    rootNodeId: "root-" + run,
    attemptOrdinal: 1,
    providerInstanceId: "codex",
    providerThreadId: "pt-" + run,
    providerTurnId: null,
    reason: "initial",
    status: "running",
    startedAt: at,
    completedAt: null,
  };
  const n = {
    id: att.rootNodeId,
    threadId: tid,
    runId: run,
    parentNodeId: null,
    rootNodeId: att.rootNodeId,
    kind: "root_turn",
    status: "running",
    countsForRun: true,
    providerThreadId: att.providerThreadId,
    providerTurnId: null,
    nativeItemRef: null,
    runtimeRequestId: null,
    checkpointScopeId: null,
    startedAt: at,
    completedAt: null,
  };
  db.prepare(
    `INSERT INTO orchestration_v2_projection_run_attempts(attempt_id,thread_id,run_id,attempt_ordinal,root_node_id,provider,provider_instance_id,provider_thread_id,status,payload_json) VALUES (?,?,?,1,?,'codex','codex',?,'running',?)`,
  ).run(att.id, tid, run, n.id, att.providerThreadId, JSON.stringify(att));
  db.prepare(
    `INSERT INTO orchestration_v2_projection_nodes(node_id,thread_id,run_id,root_node_id,kind,status,started_at,payload_json) VALUES(?,?,?,?,'root_turn','running',?,?)`,
  ).run(n.id, tid, run, n.id, at, JSON.stringify(n));
  set(db, "runs", "run_id", run, { activeAttemptId: att.id, rootNodeId: n.id });
}
function effect(db, tid, id, type, status) {
  const future = "2099-01-01T00:00:00.000Z";
  db.prepare(
    `INSERT INTO orchestration_v2_effect_outbox(effect_id,command_id,thread_id,effect_type,payload_json,status,attempt_count,available_at,created_at,updated_at,lease_owner) VALUES (?,?,?,?,?,?,1,?,?,?,?)`,
  ).run(
    id,
    "command-" + id,
    tid,
    type,
    JSON.stringify({ type, runId: "r" }),
    status,
    future,
    at,
    at,
    status === "running" ? "previous-owner" : null,
  );
}
function request(
  db,
  tid,
  id,
  { kind = "user_input", capability = "live", card, ordinal = 1, nodeId = "node-" + id } = {},
) {
  const responseCapability =
    capability === "live"
      ? { type: "live", providerSessionId: "session-" + tid }
      : { type: capability };
  const payload = {
    id,
    nodeId,
    providerTurnId: null,
    nativeRequestRef: null,
    kind,
    status: "pending",
    responseCapability,
    createdAt: at,
    resolvedAt: null,
  };
  db.prepare(
    "INSERT INTO orchestration_v2_projection_runtime_requests(runtime_request_id,thread_id,node_id,kind,status,created_at,payload_json) VALUES(?,?,?,?,'pending',?,?)",
  ).run(id, tid, nodeId, kind, at, JSON.stringify(payload));
  if (card === undefined) return;
  item(
    db,
    tid,
    "card-" + id,
    ordinal,
    "user_input_request",
    {
      status: "waiting",
      completedAt: null,
      requestId: id,
      questions: card.map((question) => ({ id: "q", header: "Question", question, options: [] })),
    },
    null,
    nodeId,
  );
  db.prepare(
    "UPDATE orchestration_v2_projection_turn_items SET status='waiting' WHERE turn_item_id=?",
  ).run("card-" + id);
}
const replayTypes = [
  "provider-runtime.continue",
  "provider-session.detach",
  "provider-thread.rollback",
  "checkpoint.capture",
  "scheduled-tasks.cleanup",
  "terminal.cleanup",
  "preview.cleanup",
  "attachment.cleanup",
  "thread-content.purge",
  "thread-title.generate",
  "delegated-tasks.stop",
];
function seed(db) {
  for (const tid of ["normal", "retry", "buffer", "archived", "deleted", "held", "effects"])
    thread(db, tid);
  addRun(db, "normal", "ordinary", 8, "queued", { queuePosition: 6 });
  addRun(db, "normal", "later", 2, "queued", {
    queuePosition: 5,
    requestedAt: "2027-01-11T00:00:00.000Z",
  });
  addRun(db, "normal", "completion", 3, "queued", { queuePosition: 8 });
  message(db, "normal", "completion", {
    createdBy: "agent",
    creationSource: "server",
    delegatedCompletion: { parentRunId: "parent", generation: 1, taskIds: [] },
  });
  addRun(db, "normal", "previously-held", 4, "queued", { queueHeld: true });
  for (const [tid, key] of [
    ["archived", "archivedAt"],
    ["deleted", "deletedAt"],
  ]) {
    addRun(db, tid, "run-" + tid, 1, "queued");
    db.prepare(
      "UPDATE orchestration_v2_projection_threads SET " +
        (tid === "archived" ? "archived_at" : "deleted_at") +
        "=? WHERE thread_id=?",
    ).run(at, tid);
    set(db, "threads", "thread_id", tid, { [key]: at });
  }
  addRun(db, "held", "already-held", 1, "queued", { queueHeld: true });
  addRun(db, "retry", "unaccepted", 1, "running");
  addRun(db, "retry", "never-started", 2, "starting");
  addRun(db, "retry", "tail", 3, "queued", { queueHeld: true, queuePosition: 17 });
  for (const [i, id] of ["unaccepted", "never-started"].entries()) {
    message(db, "retry", id);
    item(
      db,
      "retry",
      "turn-" + id,
      10 + i,
      "user_message",
      {
        messageId: "msg" + id,
        text: "prompt " + id,
        createdBy: "user",
        creationSource: "web",
        inputIntent: "turn_start",
        attachments: [],
      },
      id,
    );
  }
  records(db, "retry", "unaccepted");
  addRun(db, "buffer", "buffered", 1, "queued");
  records(db, "buffer", "buffered");
  message(db, "buffer", "buffered", {
    createdBy: "agent",
    creationSource: "provider",
    notification: { source: { kind: "system" }, outcome: "updated", summary: "Progress" },
  });
  item(
    db,
    "buffer",
    "pending-msg",
    1,
    "assistant_message",
    { status: "running", completedAt: null, messageId: "stream", text: "partial", streaming: true },
    "buffered",
    "root-buffered",
  );
  db.exec(
    "UPDATE orchestration_v2_projection_turn_items SET status='running' WHERE turn_item_id='pending-msg'",
  );
  message(db, "buffer", "buffered", {
    id: "stream",
    text: String.raw`Partial [a\_b](file.md)`,
    role: "assistant",
    createdBy: "agent",
    creationSource: "provider",
    streaming: true,
  });
  const pt = {
    id: "native-turn",
    providerThreadId: "pt-buffered",
    nodeId: "root-buffered",
    runAttemptId: "attempt-buffered",
    nativeTurnRef: null,
    ordinal: 1,
    status: "running",
    startedAt: at,
    completedAt: null,
  };
  db.prepare(
    "INSERT INTO orchestration_v2_projection_provider_turns(provider_turn_id,thread_id,provider_thread_id,node_id,run_attempt_id,ordinal,status,started_at,payload_json) VALUES(?,?,?,?,?,1,'running',?,?)",
  ).run(pt.id, "buffer", pt.providerThreadId, pt.nodeId, pt.runAttemptId, at, JSON.stringify(pt));
  for (const [i, type] of [
    "provider-turn.start",
    "provider-turn.steer",
    "provider-turn.interrupt",
    "provider-turn.restart",
    "provider-session.apply-model-selection",
    "provider-session.apply-thread-title",
    "runtime-request.respond",
  ].entries())
    effect(db, "effects", "pending-" + i, type, i % 2 ? "pending" : "running");
  effect(db, "deleted", "orphan", "provider-turn.interrupt", "running");
  thread(db, "questions");
  thread(db, "native-child");
  set(db, "threads", "thread_id", "native-child", {
    creationSource: "provider",
    lineage: {
      rootThreadId: "questions",
      parentThreadId: "questions",
      relationshipToParent: "subagent",
    },
  });
  request(db, "questions", "a-expire", { card: [], ordinal: 1 });
  request(db, "questions", "z-convert", { card: ["Continue?"], ordinal: 2 });
  request(db, "questions", "already-message", { capability: "message" });
  request(db, "native-child", "native-question", { card: ["What now?"] });
  request(db, "buffer", "buffer-card", { card: ["Ready?"], ordinal: 6, nodeId: "root-buffered" });
}
function state(db) {
  const norm = (v) =>
    JSON.parse(
      JSON.stringify(v, (_, x) => {
        if (
          typeof x === "string" &&
          /^\d{4}-\d\d-\d\dT/.test(x) &&
          Math.abs(Date.now() - Date.parse(x)) < 300000
        )
          return "now";
        if (typeof x === "string" && x.startsWith("command:runtime-reconcile:"))
          return x.replace(/:\d{4}-\d\d-\d\dT.*$/, ":now");
        return x;
      }),
    );
  const events = db
    .prepare(
      "select * from orchestration_events where command_id like 'command:runtime-reconcile:%' order by sequence",
    )
    .all()
    .map((row) => {
      assert.equal(row.correlation_id, row.command_id);
      assert(row.command_id.endsWith(":" + row.stream_id + ":" + row.occurred_at));
      const prefix =
        "event:thread:" +
        encodeURIComponent(row.stream_id) +
        ":command:" +
        encodeURIComponent(row.command_id) +
        ":";
      assert(row.event_id.startsWith(prefix));
      assert.match(row.event_id.slice(prefix.length), /^[\da-f-]{36}$/);
      const { event_id, payload_json, metadata_json, ...rest } = row;
      return { ...rest, payload: JSON.parse(payload_json), metadata: JSON.parse(metadata_json) };
    });
  const receipts = db
    .prepare(
      "select * from orchestration_command_receipts where command_type='provider-runtime.reconcile' order by result_sequence",
    )
    .all();
  for (const receipt of receipts) {
    const batch = events.filter((e) => e.command_id === receipt.command_id);
    assert.equal(receipt.result_sequence, batch.at(-1).sequence);
    assert.equal(receipt.accepted_at, batch[0].occurred_at);
  }
  const records = {};
  for (const table of tables)
    records[table] = db
      .prepare("select * from orchestration_v2_projection_" + table + " order by 1")
      .all()
      .map(({ payload_json, ...keys }) => ({ ...keys, body: JSON.parse(payload_json) }));
  return norm({
    events,
    receipts,
    records,
    effects: db.prepare("select * from orchestration_v2_effect_outbox order by effect_id").all(),
    metadata: db
      .prepare("select * from orchestration_v2_projection_metadata order by projection_name")
      .all(),
  });
}
async function checkReplay(db, session, threads) {
  const client = await connect(session);
  try {
    for (const tid of threads) {
      const rows = db
        .prepare(
          "SELECT * FROM orchestration_events WHERE stream_id=? AND command_id LIKE 'command:runtime-reconcile:%' ORDER BY sequence",
        )
        .all(tid);
      assert(rows.length > 0);
      const stream = client.stream("orchestration.subscribeThread", {
        threadId: tid,
        afterSequence: 0,
        requestCompletionMarker: true,
      });
      await until(
        () => stream.list.some((f) => f.kind === "synchronized") || stream.exit(),
        "thread replay " + tid,
      );
      assert.deepEqual(
        stream.list.map((f) => [f.kind, f.sequence]),
        [...rows.map((r) => ["event", r.sequence]), ["synchronized", undefined]],
        tid + " replay",
      );
      for (const [index, row] of rows.entries())
        assert.deepEqual(
          stream.list[index].event,
          {
            id: row.event_id,
            type: row.event_type,
            threadId: tid,
            occurredAt: row.occurred_at,
            ...JSON.parse(row.metadata_json),
            payload: JSON.parse(row.payload_json),
          },
          tid + " " + row.event_type,
        );
      assert.deepEqual(stream.list.at(-1), { kind: "synchronized" });
      stream.stop();
    }
  } finally {
    client.close();
  }
}
async function run(binary, dir) {
  await mkdir(dir);
  await withServer(binary, dir, async () => {});
  offline(dir, seed);
  const snapshots = [];
  await withServer(binary, dir, async (db, _http, session) => {
    const start = state(db);
    await checkReplay(db, session, ["normal", "buffer", "retry", "questions"]);
    assert.equal(start.records.runs.find((r) => r.run_id === "unaccepted").body.queuePosition, 1);
    assert.equal(start.records.runs.find((r) => r.run_id === "buffered").body.status, "cancelled");
    assert.equal(
      start.records.runs.find((r) => r.run_id === "run-deleted").body.queueHeld,
      undefined,
    );
    assert.equal(start.events.filter((e) => e.stream_id === "held").length, 0);
    const req = (id) =>
      start.records.runtime_requests.find((row) => row.runtime_request_id === id).body;
    assert.equal(req("z-convert").responseCapability.type, "message");
    assert.equal(req("a-expire").status, "expired");
    assert.equal(req("native-question").status, "expired");
    snapshots.push(start);
    thread(db, "shutdown");
    addRun(db, "shutdown", "queued-on-exit", 1, "queued");
    effect(db, "shutdown", "stop", "provider-turn.steer", "pending");
    request(db, "shutdown", "approval-on-exit", { kind: "auth_refresh" });
    for (const type of replayTypes) effect(db, "shutdown", "replay-" + type, type, "running");
  });
  const shutdown = offline(dir, state);
  assert.equal(
    shutdown.records.runtime_requests.find((r) => r.runtime_request_id === "approval-on-exit")
      .status,
    "cancelled",
  );
  assert.equal(
    shutdown.effects.filter(
      (e) => e.effect_id.startsWith("replay-") && e.status === "pending" && e.lease_owner === null,
    ).length,
    replayTypes.length,
  );
  snapshots.push(shutdown);
  // Capture the requeue before a fresh worker can claim these deliberately synthetic effects.
  offline(dir, (db) =>
    db.exec("DELETE FROM orchestration_v2_effect_outbox WHERE effect_id LIKE 'replay-%'"),
  );
  await withServer(binary, dir, async (db, _http, { pid }) => {
    assert.deepEqual(state(db), {
      ...shutdown,
      effects: shutdown.effects.filter((e) => !e.effect_id.startsWith("replay-")),
    });
    thread(db, "crash");
    addRun(db, "crash", "queued-at-crash", 1, "queued");
    process.kill(pid, "SIGKILL");
    await until(() => {
      try {
        process.kill(pid, 0);
        return false;
      } catch {
        return true;
      }
    }, "process loss");
  });
  assert.equal(
    offline(dir, state).records.runs.find((r) => r.run_id === "queued-at-crash").body.queueHeld,
    undefined,
  );
  await withServer(binary, dir, async (db) => {
    const s = state(db);
    assert.equal(s.records.runs.find((r) => r.run_id === "queued-at-crash").body.queueHeld, true);
    snapshots.push(s);
  });
  snapshots.push(...(await failedBatch(binary, dir + "-rollback")));
  snapshots.push(await unreadAfterRestart(binary, dir + "-unread"));
  snapshots.push(await failedStartup(binary, dir + "-startup-failure"));
  return snapshots;
}
async function unreadAfterRestart(binary, dir) {
  await mkdir(dir);
  await withServer(binary, dir, async () => {});
  offline(dir, (db) => {
    db.prepare(
      "INSERT INTO projection_projects(project_id,title,workspace_root,scripts_json,created_at,updated_at) VALUES('p','Unread',?,'[]',?,?)",
    ).run(root, at, at);
    for (const tid of ["stopped", "lost"]) {
      seedActive(db, tid, "cancelled");
      const run = "active-" + tid;
      for (const [i, intent] of ["steer", "promoted_queued_to_steer", "steer"].entries()) {
        const id = tid + "-" + i;
        const fields = {
          createdBy: "user",
          creationSource: "web",
          attachments: [],
          text: 'Check "' + id + '"',
          messageId: id,
          inputIntent: intent,
        };
        message(db, tid, run, { id, text: fields.text });
        item(db, tid, "turn-item:message:" + id, 1000001 + i, "user_message", fields, run);
        db.prepare(
          "INSERT INTO orchestration_v2_turn_item_positions(thread_id,turn_item_id,ordinal) VALUES(?,?,?)",
        ).run(tid, "turn-item:message:" + id, 1000001 + i);
        if (i < 2)
          db.prepare(
            "UPDATE orchestration_v2_projection_turn_items SET status='pending',payload_json=json_set(payload_json,'$.status','pending','$.completedAt',NULL) WHERE turn_item_id=?",
          ).run("turn-item:message:" + id);
      }
      if (tid === "stopped")
        item(
          db,
          tid,
          "stop",
          1000004,
          "run_interrupt_request",
          { message: "Stopped by user" },
          run,
        );
    }
  });
  const snapshot = (db) => ({
    runs: db
      .prepare(
        "SELECT run_id,status,json_extract(payload_json,'$.queueHeld') AS held,json_extract(payload_json,'$.queuePosition') AS pos,json_extract(payload_json,'$.userMessageId') AS msg FROM orchestration_v2_projection_runs ORDER BY thread_id,ordinal",
      )
      .all(),
    items: db
      .prepare(
        "SELECT turn_item_id,ordinal,status,type,json_extract(payload_json,'$.message') AS text,json_extract(payload_json,'$.inputIntent') AS intent,run_id FROM orchestration_v2_projection_turn_items ORDER BY thread_id,ordinal,turn_item_id",
      )
      .all(),
    events: db
      .prepare(
        "SELECT event_type,command_id,json_extract(payload_json,'$.id') AS id,metadata_json FROM orchestration_events ORDER BY sequence",
      )
      .all()
      .map(({ metadata_json, ...e }) => ({ ...e, meta: JSON.parse(metadata_json) })),
    receipts: db
      .prepare(
        "SELECT command_id,status FROM orchestration_command_receipts ORDER BY result_sequence",
      )
      .all(),
  });
  const observed = await withServer(binary, dir, async (db) => {
    await until(
      () =>
        db
          .prepare(
            "SELECT count(*) AS n FROM orchestration_v2_projection_turn_items WHERE type='system_notice' AND thread_id='stopped'",
          )
          .get().n === 2,
      "Stop notices for unread steers",
    );
    const result = snapshot(db);
    assert.deepEqual(
      result.receipts.map((r) => [r.command_id, r.status]),
      [
        ["command:unread-steer:active-lost:lost-0", "accepted"],
        ["command:unread-steer:active-lost:lost-1", "accepted"],
      ],
    );
    assert.deepEqual(
      result.runs.filter((r) => r.status === "queued").map((r) => [r.msg, r.held, r.pos]),
      [
        ["lost-0", 1, 1],
        ["lost-1", 1, 2],
      ],
    );
    for (const [i, status] of ["cancelled", "cancelled", "completed"].entries())
      assert.equal(
        result.items.find((r) => r.turn_item_id === "turn-item:message:stopped-" + i).status,
        status,
      );
    return result;
  });
  await withServer(binary, dir, async (db) => assert.deepEqual(snapshot(db), observed));
  return observed;
}
async function failedBatch(binary, dir) {
  await mkdir(dir);
  await withServer(binary, dir, async (db) => {
    for (let i = 1; i <= 34; i++) {
      const tid = "batch-" + String(i).padStart(2, "0");
      thread(db, tid);
      addRun(db, tid, "run-" + tid, 1, "queued");
      effect(db, tid, "effect-" + tid, "provider-turn.steer", "pending");
    }
    db.exec(
      "CREATE TRIGGER reject_batch BEFORE INSERT ON orchestration_command_receipts WHEN NEW.command_type='provider-runtime.reconcile' AND NEW.aggregate_id='batch-34' BEGIN SELECT RAISE(ABORT,'batch write failure'); END",
    );
  });
  const failed = offline(dir, state);
  assert.equal(failed.events.length, 32);
  assert.equal(failed.receipts.length, 32);
  for (let i = 0; i < 34; i++) {
    assert.equal(failed.records.runs[i].body.queueHeld, i < 32 ? true : undefined);
    assert.equal(failed.effects[i].status, i < 32 ? "cancelled" : "pending");
  }
  offline(dir, (db) => db.exec("DROP TRIGGER reject_batch"));
  await withServer(binary, dir, async () => {});
  const repaired = offline(dir, state);
  assert.equal(repaired.events.length, 34);
  assert.equal(repaired.receipts.length, 34);
  return [failed, repaired];
}
async function failedStartup(binary, dir) {
  await mkdir(dir);
  await withServer(binary, dir, async () => {});
  offline(dir, (db) => {
    for (const tid of ["first", "middle", "third"]) {
      thread(db, tid);
      addRun(db, tid, "run-" + tid, 1, "queued");
    }
    db.exec(
      "CREATE TRIGGER fail_startup BEFORE INSERT ON orchestration_command_receipts WHEN NEW.command_id LIKE 'command:runtime-reconcile:startup:middle:%' BEGIN SELECT RAISE(ABORT,'startup write failure'); END",
    );
  });
  await assert.rejects(
    withServer(binary, dir, async () => {
      assert.fail("unexpected ready state");
    }),
    (error) => error.actual === 1 && error.message.includes("premature server exit"),
  );
  const after = offline(dir, state);
  assert.deepEqual(
    after.events.map((e) => e.command_id),
    [
      "command:runtime-reconcile:startup:first:now",
      "command:runtime-reconcile:shutdown:middle:now",
      "command:runtime-reconcile:shutdown:third:now",
    ],
  );
  return after;
}
try {
  const results = await Promise.allSettled([
    run(official, path.join(root, "ref")),
    run(native, path.join(root, "go")),
  ]);
  for (const r of results) if (r.status === "rejected") throw r.reason;
  const [reference, go] = results.map((r) => r.value);
  for (let i = 0; i < reference.length; i++)
    for (const key of Object.keys(reference[i]))
      assert.deepEqual(go[i][key], reference[i][key], "stage " + i + " " + key);
  console.log(
    "Matched startup, shutdown, SIGKILL and restart across " +
      go[2].events.length +
      " recovery events, " +
      go[2].receipts.length +
      " command receipts and " +
      go[1].effects.length +
      " effects, plus rollback and retry across 34 threads.",
  );
} finally {
  await rm(root, { recursive: true, force: true });
}
