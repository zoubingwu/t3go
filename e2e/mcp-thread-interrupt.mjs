import assert from "node:assert/strict";
import { mkdir, mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { firstFrame, withServer } from "./server-fixture.mjs";
import { mcpClient } from "./peer-mcp-checks.mjs";
import { outsideCall } from "./mcp-transport.mjs";
import { at, runRow, thread } from "./thread-fixture.mjs";
import { seedActive, set } from "./queue-fixture.mjs";

const [official, go] = process.argv.slice(2).map((p) => resolve(p));
const root = await mkdtemp(join(tmpdir(), "t3-mcp-interrupt-"));

async function exercise(binary, restart, dir) {
  await mkdir(dir);
  const seen = {};
  let owner;
  async function call(auth, label, args, token = owner) {
    const reply = await outsideCall(
      auth.base,
      token,
      "t3_thread_interrupt",
      args,
    );
    delete reply._meta;
    seen[label] = reply;
    return reply;
  }
  const stop = {
    threadId: "stop",
    stop: true,
    runId: "unused",
    reason: " keep spaces ",
    clientRequestId: " retry/stop ",
  };
  await withServer(binary, dir, async (db, _, auth) => {
    const created = await firstFrame(auth, "projects.mutate", {
      type: "project.create",
      projectId: "p",
      commandId: "create",
      title: "Interrupt",
      workspaceRoot: dir,
    });
    assert.equal(created._tag, "Success");
    owner = await mcpClient(auth, "full-access");
    const reader = await mcpClient(auth, "read-only");
    await call(auth, "missing thread", { threadId: "absent" });
    thread(db, "idle");
    await call(auth, "idle", { threadId: "idle" });
    await call(auth, "missing run", { threadId: "idle", runId: "other" });
    await call(auth, "denied", { threadId: "idle", stop: true }, reader);
    for (const [i, status] of [
      "completed",
      "failed",
      "cancelled",
      "interrupted",
      "rolled_back",
    ].entries()) {
      runRow(db, "idle", status, i + 1, status, at, at);
      const reply = await call(auth, status, {
        threadId: "idle",
        runId: status,
      });
      assert.equal(
        reply.structuredContent?.status,
        status,
        JSON.stringify(reply),
      );
    }
    for (const name of ["stop", "cancel", "interrupt"]) {
      seedActive(db, name, "running");
      const queued = await firstFrame(auth, "orchestration.dispatchCommand", {
        type: "message.dispatch",
        commandId: "enqueue-" + name,
        threadId: name,
        messageId: "input-" + name,
        createdBy: "user",
        creationSource: "web",
        text: "queued",
        attachments: [],
        dispatchMode: { type: "queue_after_active" },
      });
      assert.equal(queued._tag, "Success", JSON.stringify(queued));
      const run = "run:thread:" + name + ":ordinal:2";
      if (name === "cancel") {
        const input = { threadId: name, runId: run, clientRequestId: "cancel" };
        assert.equal(
          (await call(auth, "cancel queued", input)).structuredContent?.status,
          "interrupt_requested",
        );
        assert.equal(
          (await call(auth, "repeat cancel", input)).structuredContent?.status,
          "cancelled",
        );
        continue;
      }
      set(db, "runs", "run_id", run, {
        status: "preparing",
        queuePosition: null,
      });
      db.prepare(
        "UPDATE orchestration_v2_projection_runs SET status='preparing' WHERE run_id=?",
      ).run(run);
      await call(auth, name + " nonlatest", {
        threadId: name,
        runId: "active-" + name,
      });
      const input =
        name === "stop"
          ? stop
          : { threadId: name, reason: "", clientRequestId: "interrupt" };
      const reply = await call(auth, name + " active", input);
      assert.deepEqual(
        reply.structuredContent,
        { threadId: name, runId: run, status: "interrupt_requested" },
        JSON.stringify(reply),
      );
      if (name === "stop")
        assert.deepEqual(await call(auth, "stop replay", stop), reply);
      else
        assert.equal(
          (await call(auth, "interrupt terminal", { ...input, runId: run }))
            .structuredContent?.status,
          "interrupted",
        );
    }
    for (const args of [
      { stop: null },
      { reason: 10 },
      { clientRequestId: " " },
      { runId: "" },
    ])
      await call(auth, "invalid " + JSON.stringify(args), {
        threadId: "idle",
        ...args,
      });
    await call(auth, "running without execution node", {
      threadId: "cancel",
      runId: "active-cancel",
      clientRequestId: "broken-run",
    });
    await call(auth, "repeated dispatch rejection", {
      threadId: "cancel",
      runId: "active-cancel",
      clientRequestId: "broken-run",
    });
    const receipt = db
      .prepare(
        "SELECT command_id FROM orchestration_command_receipts WHERE aggregate_id='cancel' AND command_id LIKE '%:thread-interrupt:broken-run'",
      )
      .get();
    assert.match(
      receipt.command_id,
      /^command:mcp:client%3A[0-9a-f-]{36}:thread-interrupt:broken-run$/,
    );
    const rejection = seen["repeated dispatch rejection"].content[0];
    assert.ok(rejection.text.includes(receipt.command_id));
    rejection.text = rejection.text.replaceAll(
      receipt.command_id,
      "<rejected command>",
    );
    await call(auth, "foreign run", { threadId: "idle", runId: "active-stop" });
    await call(auth, "idle stop", { threadId: "idle", stop: true });
  });
  await withServer(restart, dir, async (_, __, auth) => {
    assert.deepEqual(
      await call(auth, "stop replay after restart", stop),
      seen["stop active"],
    );
  });
  return seen;
}
try {
  const results = await Promise.all([
    exercise(official, official, join(root, "ref")),
    exercise(go, go, join(root, "go")),
    exercise(official, go, join(root, "ref-go")),
    exercise(go, official, join(root, "go-ref")),
  ]);
  for (const actual of results.slice(1))
    for (const key of Object.keys(results[0]))
      assert.deepEqual(actual[key], results[0][key], key);
  console.log(
    Object.keys(results[0]).length +
      " matching MCP interrupt observations across all four restart combinations",
  );
} finally {
  await rm(root, { recursive: true, force: true });
}
