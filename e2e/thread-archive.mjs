// Compare the public lifecycle commands and the thread streams driven by them.
import assert from "node:assert/strict";
import { mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { connect, firstFrame, until, withServer } from "./server-fixture.mjs";
import { at, forkThread, thread } from "./thread-fixture.mjs";

const clean = (value) =>
  JSON.parse(
    JSON.stringify(value)
      .replace(/[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}/g, "<uuid>")
      .replace(/\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z/g, "<time>"),
  );
const cmd = (id, tid = "root") => ({ type: "thread.unarchive", commandId: id, threadId: tid });

async function exercise(binary) {
  const dir = await mkdtemp(join(tmpdir(), "t3-thread-archive-"));
  const checks = [];
  const note = (label, value) => checks.push([label, clean(value)]);
  try {
    await withServer(binary, dir, async (db, get, auth) => {
      thread(db, "root");
      const archived = (id, stamp) =>
        db
          .prepare(
            "UPDATE orchestration_v2_projection_threads SET archived_at=?, payload_json=json_set(payload_json,'$.archivedAt',?) WHERE thread_id=?",
          )
          .run(stamp, stamp, id);
      archived("root", at);
      for (const [id, stamp] of [
        ["prior", "2026-01-01T00:00:00.000Z"],
        ["same", at],
        ["later", "2028-01-01T00:00:00.000Z"],
        ["active", null],
        ["deleted", at],
        ["fork", at],
      ]) {
        forkThread(db, "root", id, id !== "fork");
        archived(id, stamp);
      }
      db.prepare(
        "UPDATE orchestration_v2_projection_threads SET deleted_at=?,payload_json=json_set(payload_json,'$.deletedAt',?) WHERE thread_id='deleted'",
      ).run(at, at);
      const c = await connect(auth);
      try {
        const send = async (id, threadId) => {
          const reply = await c.call("orchestration.dispatchCommand", cmd(id, threadId));
          note(id, reply);
          return reply;
        };
        for (const id of ["active", "missing", "deleted"]) {
          assert.equal((await send("reject-" + id, id))._tag, "Failure");
          await send("reject-" + id, id);
        }
        const watch = c.stream("orchestration.subscribeThread", {
          threadId: "same",
          acceptBoundedSnapshot: true,
          requestCompletionMarker: true,
        });
        await until(() => watch.list.some((v) => v.kind === "synchronized"), "side chat stream");
        db.exec(
          "CREATE TRIGGER fail_restore BEFORE INSERT ON orchestration_events WHEN NEW.stream_id='same' BEGIN SELECT raise(ABORT,'injected'); END",
        );
        assert.equal((await send("restore"))._tag, "Failure");
        assert.equal(db.prepare("SELECT COUNT(*) n FROM orchestration_events").get().n, 0);
        db.exec("DROP TRIGGER fail_restore");
        assert.equal((await send("restore"))._tag, "Success");
        await until(() => watch.list.some((v) => v.kind === "event"), "side chat unarchive event");
        note(
          "side chat stream",
          watch.list.filter((v) => v.kind === "event"),
        );
        await send("restore");
        await send("restore", "same");
        await send("already-active");
        const rows = db
          .prepare(
            "SELECT thread_id, archived_at IS NOT NULL archived FROM orchestration_v2_projection_threads ORDER BY thread_id",
          )
          .all();
        note("archived threads", rows);
        assert.deepEqual(
          rows.filter((r) => r.archived).map((r) => r.thread_id),
          ["deleted", "fork", "prior"],
        );
        note(
          "events",
          db
            .prepare(
              "SELECT sequence,event_id,command_id,stream_id,event_type,payload_json FROM orchestration_events ORDER BY sequence",
            )
            .all()
            .map(({ payload_json, ...r }) => ({ ...r, payload: JSON.parse(payload_json) })),
        );
        note(
          "receipts",
          db
            .prepare(
              "SELECT command_id,aggregate_id,status,error,result_sequence FROM orchestration_command_receipts ORDER BY rowid",
            )
            .all(),
        );
      } finally {
        c.close();
      }
    });
    await withServer(binary, dir, async (db, get, auth) =>
      note("restart", await firstFrame(auth, "orchestration.dispatchCommand", cmd("restore"))),
    );
  } finally {
    await rm(dir, { recursive: true, force: true, maxRetries: 5 });
  }
  return checks;
}
const [official, native] = process.argv.slice(2);
const expected = await exercise(official),
  actual = await exercise(native);
for (const [i, row] of expected.entries()) assert.deepEqual(actual[i], row, row[0]);
assert.equal(actual.length, expected.length);
console.log(actual.length + " thread archive lifecycle observations matched.");
