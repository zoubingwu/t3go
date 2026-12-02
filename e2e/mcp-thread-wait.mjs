import assert from "node:assert/strict";
import { mkdir, mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { withServer } from "./server-fixture.mjs";
import { mcpClient } from "./peer-mcp-checks.mjs";
import { outsideCall } from "./mcp-transport.mjs";
import { at, thread, runRow } from "./thread-fixture.mjs";
const [official, go] = process.argv.slice(2).map((p) => resolve(p));
const root = await mkdtemp(join(tmpdir(), "t3-wait-"));
async function test(binary, dir) {
  await mkdir(dir);
  return withServer(binary, dir, async (db, _, auth) => {
    const token = await mcpClient(auth, "read-only"),
      seen = {};
    const wait = async (label, args, timeout) => {
      const value = await outsideCall(auth.base, token, "t3_thread_wait", {
        threadId: "a",
        timeoutMs: 1,
        ...args,
      });
      delete value._meta;
      if (timeout !== undefined)
        assert.equal(
          value.structuredContent?.timedOut,
          timeout,
          label + " " + JSON.stringify(value),
        );
      seen[label] = value;
    };
    await wait("absent", {});
    for (const id of ["a", "held", "rolled", "bg"]) thread(db, id);
    await wait("idle", {}, false);
    await wait("missing run", { runId: "absent" });
    runRow(db, "a", "first", 1, "completed", at, at);
    const update = (id, attrs) =>
      db
        .prepare(
          "UPDATE orchestration_v2_projection_runs SET payload_json=json_patch(payload_json,?) WHERE run_id=?",
        )
        .run(JSON.stringify(attrs), id);
    await wait("completed", {}, false);
    await wait("completed delegated", { untilDelegatedWorkSettled: true }, false);
    update("first", { outputSchema: { type: "object" } });
    await wait("wait output", { untilOutput: true }, true);
    update("first", {
      output: { value: { answer: 7 }, submittedAt: at, submittedByRunId: "first" },
    });
    await wait("output ready", { untilOutput: true }, false);
    runRow(db, "a", "second", 2, "queued", null, null);
    await wait("latest queued", {}, true);
    await wait("unrelated exact", { runId: "first" }, false);
    await wait("unrelated work", { runId: "first", untilDelegatedWorkSettled: true }, true);
    update("second", { restartContinuationOfRunId: "first" });
    await wait("follow cut", { runId: "first" }, true);
    db.prepare(
      "UPDATE orchestration_v2_projection_runs SET status='completed',completed_at=?,payload_json=json_set(payload_json,'$.completedAt',?,'$.startedAt',?,'$.status','completed') WHERE run_id='second'",
    ).run(at, at, at);
    await wait("finished continuation", { runId: "first", untilDelegatedWorkSettled: true }, false);
    runRow(db, "rolled", "only", 1, "rolled_back", at, at);
    await wait("rolled back", { threadId: "rolled", untilDelegatedWorkSettled: true }, false);
    runRow(db, "held", "done", 1, "completed", at, at);
    runRow(db, "held", "later", 2, "queued", null, null);
    update("later", { queueHeld: true });
    await wait(
      "held notification",
      { threadId: "held", runId: "done", untilDelegatedWorkSettled: true },
      false,
    );
    runRow(db, "bg", "active", 1, "running", at, null);
    const finished = wait("settled during wait", { threadId: "bg", timeoutMs: 200 }, false);
    await delay(35);
    db.prepare(
      "UPDATE orchestration_v2_projection_runs SET status='failed',completed_at=?,payload_json=json_set(payload_json,'$.completedAt',?,'$.status','failed') WHERE run_id='active'",
    ).run(at, at);
    await finished;
    return seen;
  });
}
try {
  const ref = await test(official, join(root, "ref"));
  const got = await test(go, join(root, "go"));
  for (const key of Object.keys(ref)) assert.deepEqual(got[key], ref[key], key);
  console.log(Object.keys(ref).length + " thread wait comparisons passed");
} finally {
  await rm(root, { force: true, recursive: true });
}
