// Compare removal of ordinary messages, guest messages and delegated completion deliveries.
import assert from "node:assert/strict";
import { mkdir, mkdtemp, rm } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { connect, withServer, until } from "./server-fixture.mjs";
import { at, thread } from "./thread-fixture.mjs";
import { addRun, message, set } from "./queue-fixture.mjs";

const [ref, go] = process.argv.slice(2);
const root = await mkdtemp(path.join(os.tmpdir(), "t3-queue-cancel-"));
const tid = "queue",
  op = "queued-run.cancel";
const normal = (value) =>
  JSON.parse(
    JSON.stringify(value, (_, v) => {
      if (typeof v !== "string") return v;
      if (/^\d{4}-\d\d-\d\dT/.test(v) && Math.abs(Date.now() - Date.parse(v)) < 300000)
        return "now";
      if (v.startsWith("event:thread:")) return v.replace(/:[a-f0-9-]{36}$/, ":id");
      return v;
    }),
  );
function seed(db) {
  for (const id of [tid, "archived", "deleted"]) thread(db, id);
  const ids = [
    "text",
    "absent-msg",
    "sent",
    "foreign",
    "waiting",
    "notice",
    "wake",
    "second-wake",
    "parent",
    "completed",
    "retry",
    "same",
    "no-parent",
    "bad",
  ];
  for (const [i, id] of ids.entries())
    addRun(db, tid, id, i + 1, ["parent", "completed"].includes(id) ? "completed" : "queued", {
      queueHeld: true,
    });
  for (const id of ["archived", "deleted"]) {
    addRun(db, id, id, 1, "queued", { queueHeld: true });
    const field = id === "archived" ? "archived" : "deleted";
    db.prepare(
      "UPDATE orchestration_v2_projection_threads SET " +
        field +
        "_at=?, payload_json=json_set(payload_json,'$." +
        field +
        "At',?) WHERE thread_id=?",
    ).run(at, at, id);
  }
  const guest = { shareId: "share", guestMessageId: "guest", name: "reader", text: "sent" };
  message(db, tid, "sent", { context: { version: 1, records: [], guest } });
  message(db, tid, "foreign", {
    context: { version: 1, records: [], guest: { ...guest, shareId: "old" } },
  });
  message(db, tid, "waiting", {
    context: { version: 1, records: [], guest: { ...guest, guestMessageId: "wait" } },
  });
  set(db, "threads", "thread_id", tid, {
    guestShare: {
      id: "share",
      host: "local",
      createdAt: at,
      expiresAt: at,
      guestName: "reader",
      messages: [
        { id: "guest", status: "sent", text: "sent", submittedAt: at },
        { id: "wait", status: "pending", text: "wait", submittedAt: at },
      ],
    },
  });
  message(db, tid, "text");
  message(db, tid, "notice", {
    notification: { source: { kind: "system" }, outcome: "updated", summary: "update" },
  });
  for (const [id, tasks, parent] of [
    ["wake", ["child-a"], "parent"],
    ["second-wake", ["child-b"], "parent"],
    ["no-parent", ["unknown"], "absent"],
  ])
    message(db, tid, id, {
      delegatedCompletion: { parentRunId: parent, generation: 1, taskIds: tasks },
    });
  set(db, "runs", "run_id", "parent", {
    delegatedCompletion: { disposition: "open", nextGeneration: 2, delivery: null },
  });
  for (const id of ["child-a", "child-b", "delivered"]) {
    const t = {
      id,
      threadId: tid,
      runId: "parent",
      parentNodeId: "parent-node",
      origin: "app_owned",
      createdBy: "agent",
      driver: "codex",
      providerInstanceId: "codex",
      providerThreadId: null,
      childThreadId: id + "-thread",
      nativeTaskRef: null,
      prompt: "task",
      title: null,
      model: null,
      status: "completed",
      result: "done",
      startedAt: at,
      completedAt: at,
      updatedAt: at,
      ...(id === "delivered"
        ? { completionDelivery: { state: "delivered", observedByRunId: null } }
        : {}),
    };
    db.prepare(
      "INSERT INTO orchestration_v2_projection_subagents(subagent_id,thread_id,run_id,parent_node_id,provider,driver,provider_instance_id,child_thread_id,origin,status,started_at,completed_at,updated_at,payload_json) VALUES(?,?,'parent','parent-node','codex','codex','codex',?,'app_owned','completed',?,?,?,?)",
    ).run(id, tid, t.childThreadId, at, at, at, JSON.stringify(t));
  }
  const node = {
    id: "root",
    threadId: tid,
    runId: "text",
    parentNodeId: null,
    rootNodeId: "root",
    kind: "root_turn",
    status: "pending",
    countsForRun: true,
    providerThreadId: null,
    providerTurnId: null,
    nativeItemRef: null,
    runtimeRequestId: null,
    checkpointScopeId: null,
    startedAt: null,
    completedAt: null,
  };
  db.prepare(
    "INSERT INTO orchestration_v2_projection_nodes(node_id,thread_id,run_id,root_node_id,kind,status,payload_json) VALUES('root',?,'text','root','root_turn','pending',?)",
  ).run(tid, JSON.stringify(node));
  const a = {
    id: "attempt",
    runId: "text",
    attemptOrdinal: 1,
    rootNodeId: "root",
    providerInstanceId: "codex",
    providerThreadId: "pt",
    providerTurnId: null,
    reason: "initial",
    status: "pending",
    startedAt: null,
    completedAt: null,
  };
  db.prepare(
    "INSERT INTO orchestration_v2_projection_run_attempts(attempt_id,thread_id,run_id,attempt_ordinal,root_node_id,provider,provider_instance_id,provider_thread_id,status,payload_json) VALUES('attempt',?,'text',1,'root','codex','codex','pt','pending',?)",
  ).run(tid, JSON.stringify(a));
  set(db, "runs", "run_id", "text", { rootNodeId: "root", activeAttemptId: "attempt" });
}
async function exercise(binary, dir) {
  await mkdir(dir);
  const out = {};
  const cancel = (client, commandId, runId, threadId = tid) =>
    client.call("orchestration.dispatchCommand", { type: op, commandId, threadId, runId });
  await withServer(binary, dir, async (db, http, auth) => {
    seed(db);
    const a = await connect(auth),
      b = await connect(auth);
    const get = (table, key, id) =>
      JSON.parse(
        db
          .prepare(
            "SELECT payload_json FROM orchestration_v2_projection_" +
              table +
              " WHERE " +
              key +
              "=?",
          )
          .get(id).payload_json,
      );
    try {
      const live = b.stream("orchestration.subscribeThread", {
        threadId: tid,
        afterSequence: 0,
        requestCompletionMarker: true,
      });
      await until(() => live.list.some((r) => r.kind === "synchronized"), "initial queue");
      for (const id of [
        "unknown",
        "completed",
        "text",
        "absent-msg",
        "foreign",
        "waiting",
        "sent",
        "notice",
        "wake",
        "second-wake",
        "no-parent",
        "archived",
        "deleted",
      ]) {
        out[id] = await cancel(a, id, id, ["archived", "deleted"].includes(id) ? id : tid);
        if (["wake", "second-wake"].includes(id))
          out[id + "State"] = ["parent", "child-a", "child-b", "delivered"].map((v, i) =>
            i
              ? get("subagents", "subagent_id", v).completionDelivery
              : get("runs", "run_id", v).delegatedCompletion,
          );
      }
      assert.equal(out.text._tag, "Success", JSON.stringify(out.text));
      assert.equal(out.wakeState[0].disposition, "open");
      assert.equal(out["second-wakeState"][0].disposition, "disposed");
      assert.equal(get("threads", "thread_id", tid).guestShare.messages[0].status, "dismissed");
      out.deadThread = await cancel(a, "dead-thread", "text", "nonexistent");
      out.again = await cancel(a, "other-text", "text");
      out.rejectedReplay = await cancel(a, "unknown", "same");
      out.acceptedReplay = await cancel(a, "text", "some-other-id");
      out.conflict = await cancel(a, "text", "same", "archived");
      db.exec(
        "CREATE TRIGGER cancel_failed BEFORE INSERT ON orchestration_command_receipts WHEN NEW.command_id='retry' BEGIN SELECT RAISE(ABORT,'cancel rollback'); END",
      );
      out.failure = await cancel(a, "retry", "retry");
      assert.equal(get("runs", "run_id", "retry").status, "queued");
      db.exec("DROP TRIGGER cancel_failed");
      out.retry = await cancel(a, "retry", "retry");
      out.concurrent = await Promise.all([cancel(a, "same", "same"), cancel(b, "same", "same")]);
      const snapshot = get("nodes", "node_id", "root");
      db.exec(
        "UPDATE orchestration_v2_projection_nodes SET payload_json='{}' WHERE node_id='root'",
      );
      out.corrupt = await cancel(a, "corrupt", "bad");
      db.prepare(
        "UPDATE orchestration_v2_projection_nodes SET payload_json=? WHERE node_id='root'",
      ).run(JSON.stringify(snapshot));
      const scopes = db.prepare("SELECT scopes FROM auth_sessions LIMIT 1").get().scopes;
      db.exec("UPDATE auth_sessions SET scopes='[\"orchestration:read\"]'");
      const limited = await connect(auth);
      try {
        out.denied = await cancel(limited, "denied", "bad");
      } finally {
        limited.close();
      }
      db.prepare("UPDATE auth_sessions SET scopes=?").run(scopes);
      out.badPayload = await cancel(a, "malformed", null);
      out.tables = {};
      for (const name of [
        "orchestration_events",
        "orchestration_command_receipts",
        ...["threads", "runs", "nodes", "messages", "run_attempts", "subagents"].map(
          (s) => "orchestration_v2_projection_" + s,
        ),
      ]) {
        out.tables[name] = db
          .prepare("SELECT * FROM " + name + " ORDER BY rowid")
          .all()
          .map((r) => ({
            ...r,
            ...(r.payload_json ? { payload_json: JSON.parse(r.payload_json) } : {}),
            ...(r.metadata_json ? { metadata_json: JSON.parse(r.metadata_json) } : {}),
          }));
      }
      const n = out.tables.orchestration_events.filter((e) => e.stream_id === tid).length;
      await until(
        () => live.list.filter((f) => f.kind === "event").length >= n,
        "cancel subscription",
      );
      out.live = live.list;
      live.stop();
    } finally {
      a.close();
      b.close();
    }
  });
  await withServer(binary, dir, async (db, http, auth) => {
    const a = await connect(auth);
    try {
      out.restart = await cancel(a, "text", "text");
      const after = a.stream("orchestration.subscribeThread", {
        threadId: tid,
        afterSequence: 1,
        requestCompletionMarker: true,
      });
      await until(() => after.list.some((f) => f.kind === "synchronized"), "cancel replay");
      out.resumed = after.list;
      after.stop();
    } finally {
      a.close();
    }
  });
  return normal(out);
}
try {
  const pair = await Promise.allSettled([
    exercise(ref, path.join(root, "ref")),
    exercise(go, path.join(root, "go")),
  ]);
  for (const [i, v] of pair.entries())
    if (v.status === "rejected") {
      console.error(i ? "Go" : "Release");
      throw v.reason;
    }
  const [a, b] = pair.map((v) => v.value);
  for (const k of Object.keys(a)) assert.deepEqual(b[k], a[k], k);
  console.log(
    Object.keys(a).length +
      " queue cancellation observations matched, including guest attribution, sibling delivery, failure, concurrency and restart.",
  );
} finally {
  await rm(root, { recursive: true, force: true });
}
