// Exercise metadata for transfers already present in a v0.1.15 database.
import assert from "node:assert/strict";
import { mkdir, mkdtemp, rm } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { connect, withServer } from "./server-fixture.mjs";
import { thread } from "./thread-fixture.mjs";
const temp = await mkdtemp(path.join(os.tmpdir(), "t3-handoff-"));
async function exercise(bin, i) {
  const dir = path.join(temp, String(i));
  await mkdir(dir);
  return await withServer(path.resolve(bin), dir, async (db, _get, peer) => {
    const rpc = await connect(peer);
    try {
      const found = [];
      const call = async (method, input, want) => {
        const exit = await rpc.call(method, input);
        assert.equal(exit._tag, want, JSON.stringify(exit));
        found.push(exit);
        return exit.value;
      };
      thread(db, "source");
      thread(db, "thread:import:destination");
      await call("threadHandoff.options", { threadId: "missing" }, "Failure");
      await call("threadHandoff.options", { threadId: "source" }, "Success");
      await call("threadHandoff.cancel", { threadId: "source" }, "Failure");
      await call("threadHandoff.adopt", { threadId: "source" }, "Failure");
      const set = db.prepare(
        "UPDATE orchestration_v2_projection_threads SET payload_json=json_set(payload_json,?,json(?)) WHERE thread_id=?",
      );
      set.run(
        "$.handoff",
        JSON.stringify({
          state: "pending",
          handoffId: "test",
          environmentId: "peer",
          label: "Peer",
          projectId: "p",
        }),
        "source",
      );
      await call("threadHandoff.cancel", { threadId: "source" }, "Success");
      set.run(
        "$.linkOrigin",
        JSON.stringify({ sessionId: "peer", label: "Peer", access: "auto" }),
        "thread:import:destination",
      );
      for (let i = 0; i < 2; i++)
        await call(
          "threadHandoff.adopt",
          { threadId: "thread:import:destination" },
          "Success",
        );
      const rows = db
        .prepare(
          "SELECT thread_id,json_extract(payload_json,'$.handoff') h,json_extract(payload_json,'$.linkOrigin.adopted') adopted FROM orchestration_v2_projection_threads ORDER BY thread_id",
        )
        .all();
      assert.ok(rows.some((r) => r.adopted === 1));
      assert.ok(rows.every((r) => r.h === null));
      for (const state of ["departing", "departed"]) {
        const move = {
          state,
          handoffId: "test",
          environmentId: "peer",
          label: "Peer",
          projectId: "p",
          ...(state === "departed" ? { threadId: "remote" } : {}),
        };
        set.run("$.handoff", JSON.stringify(move), "source");
        const id = "message-" + state;
        await call(
          "orchestration.dispatchCommand",
          {
            type: "message.dispatch",
            commandId: id,
            threadId: "source",
            messageId: id,
            createdBy: "user",
            creationSource: "web",
            text: "test",
            attachments: [],
            dispatchMode: { type: "queue_after_active" },
          },
          "Failure",
        );
        assert.match(JSON.stringify(found.at(-1)), /ThreadMovedError/);
      }
      return found;
    } finally {
      rpc.close();
    }
  });
}
try {
  const [ref, go] = process.argv.slice(2);
  assert.deepEqual(await exercise(go, 1), await exercise(ref, 0));
  console.log("Handoff options, cancellation and adoption matched.");
} finally {
  await rm(temp, { recursive: true, force: true });
}
