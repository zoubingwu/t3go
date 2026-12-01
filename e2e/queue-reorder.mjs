// Drive the queue command through two authenticated WebSocket clients on each release.
import assert from "node:assert/strict";
import { mkdir, mkdtemp, rm } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { connect, until, withServer } from "./server-fixture.mjs";
import { at, thread } from "./thread-fixture.mjs";
import { addRun, message, set } from "./queue-fixture.mjs";

const root = await mkdtemp(path.join(os.tmpdir(), "t3-queue-reorder-"));
const [official, native] = process.argv.slice(2);
const op = "queued-run.reorder";
const normalize = (v) =>
  JSON.parse(
    JSON.stringify(v, (_, x) => {
      if (typeof x !== "string") return x;
      if (/^\d{4}-\d\d-\d\dT/.test(x) && Math.abs(Date.now() - Date.parse(x)) < 300000)
        return "now";
      if (x.startsWith("event:thread:")) return x.replace(/:[a-f0-9-]{36}$/, ":UUID");
      return x;
    }),
  );
function dbState(db) {
  const parse = ({ payload_json, metadata_json, ...other }) => ({
    ...other,
    ...(payload_json && { payload: JSON.parse(payload_json) }),
    ...(metadata_json && { metadata: JSON.parse(metadata_json) }),
  });
  return {
    events: db
      .prepare(
        "select * from orchestration_events where command_id in (select command_id from orchestration_command_receipts where command_type=?) order by sequence",
      )
      .all(op)
      .map(parse),
    receipts: db
      .prepare("select * from orchestration_command_receipts where command_type=? order by rowid")
      .all(op),
    runs: db
      .prepare("select * from orchestration_v2_projection_runs order by run_id")
      .all()
      .map(parse),
  };
}
function seed(db) {
  for (const tid of ["queue", "archived", "deleted", "empty"]) thread(db, tid);
  for (const [i, id] of ["one", "two", "three", "auto", "notice", "ended"].entries())
    addRun(db, "queue", id, i + 1, id === "ended" ? "completed" : "queued", {
      queueHeld: true,
      ...(id === "two" && { rootNodeId: "node-two", queuePosition: 9 }),
    });
  message(db, "queue", "auto", {
    createdBy: "agent",
    creationSource: "server",
    delegatedCompletion: { parentRunId: "parent", generation: 1, taskIds: [] },
  });
  message(db, "queue", "notice", {
    createdBy: "agent",
    creationSource: "provider",
    notification: { source: { kind: "system" }, outcome: "updated", summary: "Progress" },
  });
  for (const key of ["archived", "deleted"]) {
    db.prepare(
      "UPDATE orchestration_v2_projection_threads SET " + key + "_at=? WHERE thread_id=?",
    ).run(at, key);
    set(db, "threads", "thread_id", key, { [key + "At"]: at });
    addRun(db, key, key, 1, "queued", { queueHeld: true });
  }
}
async function exercise(binary, dir) {
  const results = {};
  await mkdir(dir);
  const command = (socket, id, runId, beforeRunId, threadId = "queue") =>
    socket.call("orchestration.dispatchCommand", {
      type: op,
      threadId,
      commandId: id,
      runId,
      beforeRunId,
    });
  await withServer(binary, dir, async (db, http, session) => {
    seed(db);
    const a = await connect(session),
      b = await connect(session);
    const send = (id, run, before, tid) => command(a, id, run, before, tid);
    try {
      const live = b.stream("orchestration.subscribeThread", {
        threadId: "queue",
        requestCompletionMarker: true,
      });
      await until(() => live.list.some((f) => f.kind === "synchronized"), "initial snapshot");
      for (const [id, run, before, tid] of [
        ["missing", "unknown", null],
        ["ended", "ended", null],
        ["missing-thread", "one", null, "missing"],
        ["auto", "auto", "unknown"],
        ["notification", "notice", null],
        ["before-auto", "unknown", "auto"],
        ["ahead", "two", "auto"],
        ["before-missing", "two", "unknown"],
        ["before-self", "two", "two"],
        ["empty", "one", null, "empty"],
        ["archived", "archived", null, "archived"],
        ["deleted", "deleted", null, "deleted"],
        ["first", "two", "one"],
        ["noop", "two", "one"],
        ["end", "two", null],
        ["repeat-end", "two", null],
        ["replay", "three", "one"],
      ])
        results[id] = await send(id, run, before, tid);
      results.replayed = await send("replay", "unknown", null);
      results.conflict = await send("replay", "archived", null, "archived");
      results.rejectedReplay = await send("before-self", "two", null);
      results.concurrent = await Promise.all([
        command(a, "same", "two", "three"),
        command(b, "same", "two", "three"),
      ]);
      db.exec(
        "CREATE TRIGGER fail_reorder BEFORE INSERT ON orchestration_command_receipts WHEN NEW.command_id='retry' BEGIN SELECT RAISE(ABORT,'queue rollback'); END",
      );
      results.failed = await send("retry", "one", "three");
      assert.equal(
        db.prepare("SELECT count(*) AS n FROM orchestration_events WHERE command_id='retry'").get()
          .n,
        0,
      );
      db.exec("DROP TRIGGER fail_reorder");
      results.retry = await send("retry", "one", "three");
      const final = dbState(db);
      const queueEvents = final.events.filter((e) => e.stream_id === "queue");
      assert(queueEvents.length > 0);
      assert.equal(results.first._tag, "Success");
      assert.equal(results.retry._tag, "Success");
      await until(
        () => live.list.filter((e) => e.kind === "event").length >= queueEvents.length,
        "queue changes",
      );
      results.live = live.list.filter((e) => e.kind === "event");
      live.stop();
      for (const [id, fields] of [
        ["no-before", { runId: "one" }],
        ["empty-id", { runId: " ", beforeRunId: null }],
        ["bad-before", { runId: "two", beforeRunId: 2 }],
      ]) {
        results[id] = await a.call("orchestration.dispatchCommand", {
          type: op,
          threadId: "queue",
          commandId: id,
          ...fields,
        });
      }
      const savedPayload = db
        .prepare("SELECT payload_json FROM orchestration_v2_projection_runs WHERE run_id='ended'")
        .get().payload_json;
      db.exec("UPDATE orchestration_v2_projection_runs SET payload_json='{}' WHERE run_id='ended'");
      results.badRun = await send("bad-run", "two", "one");
      db.prepare(
        "UPDATE orchestration_v2_projection_runs SET payload_json=? WHERE run_id='ended'",
      ).run(savedPayload);
      const msgPayload = db
        .prepare(
          "SELECT payload_json FROM orchestration_v2_projection_messages WHERE message_id='msgauto'",
        )
        .get().payload_json;
      db.exec(
        "UPDATE orchestration_v2_projection_messages SET payload_json='{}' WHERE message_id='msgauto'",
      );
      results.badMessage = await send("bad-message", "two", "one");
      db.prepare(
        "UPDATE orchestration_v2_projection_messages SET payload_json=? WHERE message_id='msgauto'",
      ).run(msgPayload);
      const currentScopes = db.prepare("SELECT scopes FROM auth_sessions LIMIT 1").get().scopes;
      db.exec("UPDATE auth_sessions SET scopes='[]'");
      const guest = await connect(session);
      try {
        results.denied = await command(guest, "denied", "one", null);
      } finally {
        guest.close();
        db.prepare("UPDATE auth_sessions SET scopes=?").run(currentScopes);
      }
      results.saved = final;
    } finally {
      a.close();
      b.close();
    }
  });
  await withServer(binary, dir, async (db, http, session) => {
    const client = await connect(session);
    try {
      results.afterRestart = await command(client, "same", "absent", null);
      const resume = client.stream("orchestration.subscribeThread", {
        threadId: "queue",
        afterSequence: 0,
        requestCompletionMarker: true,
      });
      await until(() => resume.list.some((f) => f.kind === "synchronized"), "reconnect");
      results.resume = resume.list;
      resume.stop();
    } finally {
      client.close();
    }
  });
  return normalize(results);
}
try {
  const out = await Promise.allSettled([
    exercise(official, path.join(root, "ref")),
    exercise(native, path.join(root, "go")),
  ]);
  for (const r of out) if (r.status === "rejected") throw r.reason;
  const [ref, go] = out.map((r) => r.value);
  for (const name of Object.keys(ref)) assert.deepEqual(go[name], ref[name], name);
  console.log(
    Object.keys(ref).length +
      " matched queue reorder observations including rollback, two-client replay and restart.",
  );
} finally {
  await rm(root, { recursive: true, force: true });
}
