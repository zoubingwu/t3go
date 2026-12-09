// Replay persisted message and turn-item updates through both WebSocket encoders.
import assert from "node:assert/strict";
import { mkdtemp, mkdir, rm } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { connect, until, withServer } from "./server-fixture.mjs";
import { thread, item, at } from "./thread-fixture.mjs";
const root = await mkdtemp(path.join(os.tmpdir(), "t3-deltas-"));
async function run(bin, index) {
  const home = path.join(root, String(index));
  await mkdir(home);
  return withServer(path.resolve(bin), home, async (db, _, auth) => {
    thread(db, "deltas");
    item(db, "deltas", "reply", 1, "assistant_message", {
      messageId: "m",
      text: "",
      streaming: true,
      status: "running",
      completedAt: null,
    });
    const turn = JSON.parse(
      db
        .prepare(
          "SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE turn_item_id='reply'",
        )
        .get().payload_json,
    );
    const message = {
      id: "m",
      threadId: "deltas",
      runId: null,
      nodeId: null,
      role: "assistant",
      createdBy: "agent",
      creationSource: "provider",
      text: "",
      attachments: [],
      streaming: true,
      createdAt: at,
      updatedAt: at,
    };
    const insert = db.prepare(
      "INSERT INTO orchestration_events(event_id,aggregate_kind,stream_id,stream_version,event_type,occurred_at,actor_kind,payload_json,metadata_json,application_event_version) VALUES(?,'thread','deltas',?,?,?,'server',?, '{\"providerInstanceId\":\"codex\",\"driver\":\"codex\"}',2)",
    );
    let n = 0;
    const add = (kind, v) =>
      insert.run("delta-" + ++n, n, kind, at, JSON.stringify(v));
    for (const [text, done] of [
      ["a", false],
      ["a🌱", false],
      ["a🌱b", false],
      ["changed", false],
      ["changed!", true],
    ]) {
      add("message.updated", { ...message, text, streaming: !done });
      add("turn-item.updated", {
        ...turn,
        text,
        streaming: !done,
        status: done ? "completed" : "running",
        completedAt: done ? at : null,
      });
      const marker = {
        ...turn,
        id: "marker-" + n,
        type: "reasoning",
        text: "done",
        streaming: false,
        status: "completed",
        completedAt: at,
      };
      delete marker.messageId;
      add("turn-item.updated", marker);
    }
    const client = await connect(auth);
    try {
      const stream = client.stream("orchestration.subscribeThread", {
        threadId: "deltas",
        afterSequence: 0,
        requestCompletionMarker: true,
        acceptTextDeltas: true,
      });
      await until(
        () =>
          stream.exit() || stream.list.some((v) => v.kind === "synchronized"),
        "synchronize delta replay",
      );
      assert.ok(!stream.exit(), JSON.stringify(stream.exit()));
      assert.ok(
        stream.list.some(
          (v) => v.kind === "text-delta" && v.chunk === "b" && v.offset === 3,
        ),
        JSON.stringify(stream.list).slice(0, 1200),
      );
      assert.ok(stream.list.some((v) => v.done && v.chunk === "!"));
      return stream.list;
    } finally {
      client.close();
    }
  });
}
try {
  const [ref, go] = process.argv.slice(2);
  assert.deepEqual(await run(go, 1), await run(ref, 0));
  console.log(
    "Thread text deltas, UTF-16 offsets, full replacements and completion matched.",
  );
} finally {
  await rm(root, { recursive: true, force: true });
}
