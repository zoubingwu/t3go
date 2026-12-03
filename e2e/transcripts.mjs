// Compare the full-history HTTP export to the pinned release, including its JSONL byte limit.
import assert from "node:assert/strict";
import { createRequire } from "node:module";
import { mkdtemp, readFile, rm } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { withServer } from "./server-fixture.mjs";
const [official, ported, source] = process.argv.slice(2).map((s) => path.resolve(s));
const require = createRequire(path.join(source, "apps/server/package.json"));
const DateTime = await import(require.resolve("effect/DateTime"));
const { threadTranscriptHeader } = await import(
  path.join(source, "packages/shared/src/threadTranscript.ts")
);
import { at, thread, runRow, item } from "./thread-fixture.mjs";
const limit = 50 * 1024 * 1024;
function attempt(db, runId, status) {
  const id = "attempt-" + runId,
    node = "node-" + runId;
  const a = {
    id,
    runId,
    attemptOrdinal: 1,
    rootNodeId: node,
    providerInstanceId: "codex",
    providerThreadId: "provider",
    providerTurnId: null,
    reason: "initial",
    status,
    startedAt: at,
    completedAt: at,
  };
  db.prepare(`INSERT INTO orchestration_v2_projection_run_attempts(attempt_id,thread_id,run_id,attempt_ordinal,root_node_id,provider,
 provider_instance_id,provider_thread_id,status,payload_json) VALUES(?,'a',?,1,?,'codex','codex','provider',?,?)`).run(
    id,
    runId,
    node,
    status,
    JSON.stringify(a),
  );
}
function seed(db) {
  thread(db, "a");
  thread(db, "large");
  thread(db, "empty");
  const fork = { type: "run", threadId: "a", runId: "run-7" };
  thread(db, "fork", fork);
  thread(db, "side", fork, true);
  thread(db, "fixed", fork, false, ["run-1", "run-6"]);
  thread(db, "nested", { type: "run", threadId: "fork", runId: "child-run" });
  item(db, "large", "command", 1, "command_execution", {
    input: "echo",
    output: "<>\u4e16\u2028\u2029&\u0001\n",
  });
  item(db, "a", "legacy", 1, "assistant_message", {
    messageId: "m0",
    text: "\u65e7",
    streaming: false,
  });
  const states = [
    "completed",
    "queued",
    "cancelled",
    "cancelled",
    "rolled_back",
    "rolled_back",
    "completed",
    "completed",
  ];
  for (const [i, status] of states.entries()) {
    const id = "run-" + (i + 1);
    const queued = i === 1 || i === 2;
    runRow(
      db,
      "a",
      id,
      i + 1,
      status,
      queued ? null : at,
      i === 4 ? "2027-01-01T00:00:00.000Z" : i === 5 ? "2027-02-01T00:00:00.000Z" : at,
    );
    item(
      db,
      "a",
      "user-" + i,
      i + 2,
      "user_message",
      {
        createdBy: "user",
        creationSource: "web",
        messageId: "m" + (i + 1),
        inputIntent: "queued_turn",
        text: "msg" + i,
        attachments: [],
      },
      id,
    );
  }
  attempt(db, "run-7", "superseded");
  attempt(db, "run-8", "superseded");
  item(
    db,
    "a",
    "hidden-interrupt",
    12,
    "run_interrupt_result",
    { message: "hidden" },
    "run-7",
    "node-run-7",
  );
  item(db, "a", "stop", 13, "run_interrupt_request", { message: "stop" }, "run-8", "node-run-8");
  item(
    db,
    "a",
    "stopped",
    14,
    "run_interrupt_result",
    { message: "stopped" },
    "run-8",
    "node-run-8",
  );
  const insertMessage =
    db.prepare(`INSERT INTO orchestration_v2_projection_messages(message_id,thread_id,role,streaming,created_at,updated_at,payload_json)
  VALUES(?,'a','user',0,?,?,?)`);
  for (const id of ["z", "Z", "á", "a", "m1", "m0", "2", "10"]) {
    const created = id === "m0" ? "2027-02-01T00:00:00.000Z" : at;
    const m = {
      id,
      threadId: "a",
      role: "user",
      createdBy: "user",
      creationSource: "web",
      runId: null,
      nodeId: null,
      text: id,
      attachments: [],
      streaming: false,
      createdAt: created,
      updatedAt: at,
    };
    insertMessage.run(id, created, at, JSON.stringify(m));
  }
  runRow(db, "fork", "child-run", 1, "completed", at, at);
  item(db, "fork", "child", 1, "system_notice", { message: "child" }, "child-run");
}
async function errorBody(response, expectedStatus) {
  assert.equal(response.status, expectedStatus);
  const json = await response.json();
  assert.match(json.traceId, /^[a-f0-9]{32}$/);
  delete json.traceId;
  return json;
}
async function exercise(binary) {
  const dir = await mkdtemp(path.join(os.tmpdir(), "t3go-transcript-"));
  try {
    return await withServer(binary, dir, async (db, open, { base, cookie }) => {
      seed(db);
      const route = (id) => "/api/orchestration/threads/" + id + "/transcript";
      const read = async (id) => {
        const r = await open(route(id));
        const body = await r.text();
        return { status: r.status, body: body ? JSON.parse(body) : null };
      };
      const results = {};
      results.unauth = await errorBody(await open(route("a"), false), 401);
      for (const protocol of [undefined, "1", "bad"]) {
        const bad = await fetch(base + route("a"), {
          headers: { cookie, ...(protocol && { "x-t3-orchestration-protocol": protocol }) },
        });
        assert.equal(bad.status, 400);
        assert.equal(await bad.text(), "");
      }
      const permissions = db.prepare("SELECT scopes FROM auth_sessions").get().scopes;
      db.prepare("UPDATE auth_sessions SET scopes=?").run('["terminal:read"]');
      results.forbidden = await errorBody(await open(route("a")), 403);
      assert.equal((await fetch(base + route("a"), { headers: { cookie } })).status, 400);
      db.prepare("UPDATE auth_sessions SET scopes=?").run(permissions);
      const full = await open("/api/orchestration/threads/a");
      assert.equal(full.status, 200);
      results.messageOrder = (await full.json()).projection.messages.map((m) => m.id);
      assert.deepEqual(results.messageOrder.slice(0, 2), ["m0", "m1"]);
      results.missing = await errorBody(await open(route("none")), 404);
      for (const id of ["a", "empty", "side", "fork", "fixed", "nested"]) {
        results[id] = await read(id);
        assert.equal(results[id].status, 200, id);
      }
      for (const [id, ids] of Object.entries({
        fork: ["legacy", "user-0", "user-3", "user-5", "user-6", "turn-item:fork:fork", "child"],
        fixed: ["legacy", "user-0", "user-5", "turn-item:fork:fixed"],
        nested: [
          "legacy",
          "user-0",
          "user-3",
          "user-5",
          "user-6",
          "turn-item:fork:fork",
          "child",
          "turn-item:fork:nested",
        ],
      }))
        assert.deepEqual(
          results[id].body.items.map((x) => x.sourceItemId),
          ids,
          id,
        );
      assert.equal(results.a.status, 200);
      assert.deepEqual(
        results.a.body.items.map((x) => x.sourceItemId),
        ["legacy", "user-0", "user-3", "user-6", "user-7", "stop", "stopped"],
      );
      assert.deepEqual(results.empty.body.items, []);
      assert.deepEqual(results.side.body.items, []);
      const first = await read("large");
      assert.equal(first.status, 200);
      const t = first.body;
      const environmentId = (
        await readFile(path.join(dir, "userdata/environment-id"), "utf8")
      ).trim();
      const header = threadTranscriptHeader(environmentId, {
        ...t,
        updatedAt: DateTime.makeUnsafe(t.updatedAt),
      });
      const baseSize =
        Buffer.byteLength(header) + Buffer.byteLength(JSON.stringify(t.items[0])) + 1;
      const template = JSON.stringify(t.items[0].item);
      const pad = db.prepare(
        `UPDATE orchestration_v2_projection_turn_items SET payload_json=json_set(?,'$.output',json_extract(?,'$.output') || printf('%.*c',?,'x')) WHERE turn_item_id='command'`,
      );
      pad.run(template, template, limit - baseSize);
      const equal = await open(route("large"));
      assert.equal(equal.status, 200, "exactly 50 MiB");
      for await (const _ of equal.body) {
      } // Consume the response before resizing the fixture.
      pad.run(template, template, limit - baseSize + 1);
      results.tooLarge = await errorBody(await open(route("large")), 400);
      const set = db.prepare(
        "UPDATE orchestration_v2_projection_turn_items SET payload_json=? WHERE turn_item_id='command'",
      );
      db.prepare(
        `UPDATE orchestration_v2_projection_turn_items SET payload_json=json_set(?,'$.obsolete',printf('%.*c',?,'x')) WHERE turn_item_id='command'`,
      ).run(template, limit + 1);
      assert.deepEqual(await read("large"), first);
      db.exec(
        `UPDATE orchestration_v2_projection_turn_items SET payload_json=replace(payload_json,'"obsolete":','"deep":'||printf('%.*c',1001,'[')||printf('%.*c',1001,']')||',"obsolete":') WHERE turn_item_id='command'`,
      );
      assert.deepEqual(await read("large"), first);
      db.prepare(`UPDATE orchestration_v2_projection_turn_items SET type='dynamic_tool',payload_json=json_set(?,'$.type','dynamic_tool','$.toolName',NULL,
    '$.output',json_array(json_object('text',printf('%.*c',?,'x')))) WHERE turn_item_id='command'`).run(
        template,
        limit + 1,
      );
      assert.deepEqual(await errorBody(await open(route("large")), 400), results.tooLarge);
      set.run(template);
      db.exec(
        "UPDATE orchestration_v2_projection_turn_items SET type='command_execution' WHERE turn_item_id='command'",
      );
      pad.run(template, template, 2 * 1024 * 1024);
      const statuses = await Promise.all([
        ...Array.from({ length: 8 }, async () => {
          const r = await open(route("large"));
          for await (const _ of r.body) {
          }
          return r.status;
        }),
        (async () => {
          const r = await open("/api/orchestration/threads/empty");
          assert.ok((await r.json()).projection);
          return r.status;
        })(),
      ]);
      assert.ok(statuses.every((s) => s === 200));
      runRow(db, "large", "removed", 1, "rolled_back", at, at);
      db.prepare(`UPDATE orchestration_v2_projection_turn_items SET run_id='removed',
      payload_json=json_set(?,'$.runId','removed','$.output',printf('%.*c',?,'x')) WHERE turn_item_id='command'`).run(
        template,
        limit + 1,
      );
      const rolled = await read("large");
      assert.equal(rolled.status, 200);
      assert.deepEqual(rolled.body.items, []);
      db.prepare(`INSERT INTO orchestration_v2_projection_provider_sessions(provider_session_id,thread_id,provider,provider_instance_id,status,updated_at,payload_json)
        VALUES('unbound','a','codex','codex','closed',?,'{}')`).run(at);
      assert.deepEqual(await read("a"), results.a);
      db.exec(
        "INSERT INTO orchestration_v2_projection_provider_session_bindings(thread_id,provider_session_id) VALUES('a','unbound')",
      );
      results.corruptSession = await errorBody(await open(route("a")), 500);
      db.exec(
        "DELETE FROM orchestration_v2_projection_provider_session_bindings WHERE provider_session_id='unbound'",
      );
      db.exec(
        "UPDATE orchestration_v2_projection_runs SET payload_json=json_remove(payload_json,'$.status') WHERE run_id='run-1'",
      );
      results.corrupt = await errorBody(await open(route("a")), 500);
      return results;
    });
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}
const ref = await exercise(official);
const actual = await exercise(ported);
for (const name of Object.keys(ref)) assert.deepEqual(actual[name], ref[name], name);
console.log(
  "Matched transcript exports, visibility, errors, concurrent requests and the 50 MiB boundary.",
);
