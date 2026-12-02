// Compare public deletion, cascaded events, receipts and cleanup through a real server restart.
import assert from "node:assert/strict";
import { mkdtemp, rm } from "node:fs/promises";
import { join } from "node:path";
import { tmpdir } from "node:os";
import { connect, firstFrame, until, withServer } from "./server-fixture.mjs";
import { at, forkThread, runRow, thread } from "./thread-fixture.mjs";
import { message, set } from "./queue-fixture.mjs";

const future = "2099-01-01T00:00:00.000Z";
const normalize = (v) =>
  JSON.parse(
    JSON.stringify(v)
      .replace(/\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z/g, "<time>")
      .replace(/[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}/g, "<uuid>"),
  );
const command = (commandId, threadId, opts) => ({
  type: "thread.delete",
  commandId,
  threadId,
  ...opts,
});

function effect(db, id, tid, type, status = "pending") {
  db.prepare(
    `INSERT INTO orchestration_v2_effect_outbox(effect_id,command_id,thread_id,effect_type,payload_json,status,attempt_count,available_at,created_at,updated_at)
  VALUES(?,'fixture',?,?,?,?,0,?,?,?)`,
  ).run(id, tid, type, JSON.stringify({ type }), status, future, at, at);
}

async function exercise(binary) {
  const dir = await mkdtemp(join(tmpdir(), "t3-thread-delete-"));
  const observations = [];
  const note = (name, data) => observations.push([name, normalize(data)]);
  let deletedAt;
  try {
    await withServer(binary, dir, async (db, get, auth) => {
      const client = await connect(auth);
      try {
        const send = async (id, tid, opts) => {
          const v = await client.call("orchestration.dispatchCommand", command(id, tid, opts));
          note("dispatch " + id, v);
          return v;
        };
        for (const id of ["root", "unused", "message-only", "run-only"]) thread(db, id);
        for (const [id, side] of [
          ["side", true],
          ["archived-side", true],
          ["old-side", true],
          ["ordinary", false],
        ])
          forkThread(db, "root", id, side);
        for (const [id, key, col] of [
          ["old-side", "deletedAt", "deleted_at"],
          ["archived-side", "archivedAt", "archived_at"],
        ]) {
          set(db, "threads", "thread_id", id, { [key]: at });
          db.prepare(
            "UPDATE orchestration_v2_projection_threads SET " + col + "=? WHERE thread_id=?",
          ).run(at, id);
        }
        runRow(db, "side", "side-run", 1, "queued", null, null);
        runRow(db, "run-only", "history", 1, "completed", at, at);
        message(db, "message-only", null, { id: "orphan-message" });
        for (const t of ["root", "side", "archived-side", "unused"])
          effect(db, "hold-" + t, t, "terminal.cleanup");
        for (const t of ["root", "side"]) {
          effect(db, "continue-" + t, t, "provider-runtime.continue");
          effect(db, "title-" + t, t, "thread-title.generate");
        }
        await send("bad", "missing", { onlyIfUnused: "yes" });
        await send("blank", " ");
        await send("null-guard", "missing", { onlyIfUnused: null });
        await send("missing", "missing");
        await send("missing", "missing");
        for (const t of ["run-only", "message-only"]) {
          assert.equal((await send("guard-" + t, t, { onlyIfUnused: true }))._tag, "Success");
          assert.equal(
            db
              .prepare(
                "SELECT deleted_at FROM orchestration_v2_projection_threads WHERE thread_id=?",
              )
              .get(t).deleted_at,
            null,
          );
        }
        db.exec("DELETE FROM orchestration_v2_projection_messages WHERE thread_id='message-only'");
        await send("guard-message-only", "message-only");
        assert.equal(
          db
            .prepare(
              "SELECT deleted_at FROM orchestration_v2_projection_threads WHERE thread_id='message-only'",
            )
            .get().deleted_at,
          null,
        );
        thread(db, "damaged");
        set(db, "threads", "thread_id", "damaged", { title: 12 });
        const subscribe = async (threadId, options) =>
          note(
            "subscribe " + threadId,
            await firstFrame(auth, "orchestration.subscribeThread", {
              threadId,
              requestCompletionMarker: true,
              ...options,
            }),
          );
        const read = async (threadId) =>
          note(
            "projection " + threadId,
            await client.call("orchestration.getThreadProjection", { threadId }),
          );
        for (const id of ["missing", "old-side", "damaged"]) {
          await read(id);
          await subscribe(id, {});
          await subscribe(id, { acceptBoundedSnapshot: true });
          await subscribe(id, { afterSequence: 0 });
          await subscribe(id, { afterSequence: 42 });
        }
        await send("invalid-root", "damaged");
        await send("invalid-root", "damaged");
        set(db, "threads", "thread_id", "damaged", { title: "repaired" });
        forkThread(db, "damaged", "damaged-side", true);
        set(db, "threads", "thread_id", "damaged-side", { runtimeMode: 123 });
        await send("invalid-child", "damaged");
        set(db, "threads", "thread_id", "damaged-side", { runtimeMode: "auto" });
        runRow(db, "damaged-side", "invalid-run", 1, "completed", at, at);
        set(db, "runs", "run_id", "invalid-run", { providerInstanceId: 123 });
        await read("damaged-side");
        await subscribe("damaged-side", {});
        await subscribe("damaged-side", { acceptBoundedSnapshot: true });
        await send("invalid-child-run", "damaged");
        db.exec("DELETE FROM orchestration_v2_projection_runs WHERE run_id='invalid-run'");
        const watcher = await connect(auth);
        try {
          const topics = ["root", "side"].map((threadId) =>
            watcher.stream("orchestration.subscribeThread", {
              threadId,
              acceptBoundedSnapshot: true,
              requestCompletionMarker: true,
            }),
          );
          const shell = watcher.stream("orchestration.subscribeShell", {
            requestCompletionMarker: true,
          });
          await until(
            () => [...topics, shell].every((t) => t.list.some((e) => e.kind === "synchronized")),
            "subscribers synchronized",
          );
          db.exec(`CREATE TRIGGER fail_side BEFORE INSERT ON orchestration_events WHEN NEW.stream_id='side' AND NEW.event_type='thread.deleted'
     BEGIN SELECT raise(ABORT,'injected');END;`);
          assert.equal((await send("atomic", "root", { onlyIfUnused: true }))._tag, "Failure");
          assert.equal(
            db
              .prepare("SELECT COUNT(*) n FROM orchestration_events WHERE command_id='atomic'")
              .get().n,
            0,
          );
          assert.equal(
            db
              .prepare(
                "SELECT COUNT(*) n FROM orchestration_command_receipts WHERE command_id='atomic'",
              )
              .get().n,
            0,
          );
          db.exec("DROP TRIGGER fail_side");
          const success = await send("atomic", "root", { onlyIfUnused: true });
          assert.equal(success._tag, "Success");
          await until(
            () =>
              topics.every((t) =>
                t.list.some((e) => e.kind === "event" && e.event.type === "thread.deleted"),
              ),
            "parent and side delete events",
          );
          await until(
            () => shell.list.filter((e) => e.kind === "thread.removed").length === 3,
            "shell removal",
          );
          for (const [i, t] of topics.entries())
            note(
              "stream " + i,
              t.list.filter((e) => e.kind === "event"),
            );
          note(
            "shell removed",
            shell.list
              .filter((e) => e.kind === "thread.removed")
              .sort((a, b) => a.threadId.localeCompare(b.threadId)),
          );
          await send("atomic", "root");
          await send("atomic", "side");
        } finally {
          watcher.close();
        }
        const tomb = () =>
          db
            .prepare(
              "SELECT deleted_at FROM orchestration_v2_projection_threads WHERE thread_id='root'",
            )
            .get().deleted_at;
        deletedAt = tomb();
        await send("repeat", "root");
        assert.equal(tomb(), deletedAt);
        await Promise.all([send("unused-delete", "unused"), send("unused-delete", "unused")]);
        note(
          "threads",
          db
            .prepare(
              "SELECT thread_id,deleted_at IS NOT NULL AS deleted FROM orchestration_v2_projection_threads ORDER BY thread_id",
            )
            .all(),
        );
        note(
          "events",
          db
            .prepare(
              "SELECT event_id,command_id,stream_id,event_type,metadata_json FROM orchestration_events ORDER BY sequence",
            )
            .all()
            .map(({ metadata_json, ...r }) => ({ ...r, metadata: JSON.parse(metadata_json) })),
        );
        note(
          "receipts",
          db
            .prepare(
              "SELECT command_id,aggregate_id,status,error,result_sequence FROM orchestration_command_receipts ORDER BY rowid",
            )
            .all(),
        );
        note(
          "effects",
          db
            .prepare(
              "SELECT effect_id,command_id,thread_id,status,last_error,payload_json FROM orchestration_v2_effect_outbox ORDER BY rowid",
            )
            .all()
            .map(({ payload_json, ...r }) => ({ ...r, request: JSON.parse(payload_json) })),
        );
        db.prepare("DELETE FROM orchestration_v2_effect_outbox WHERE command_id='fixture'").run();
      } finally {
        client.close();
      }
    });
    await withServer(binary, dir, async (db, get, auth) => {
      note(
        "restart replay",
        await firstFrame(auth, "orchestration.dispatchCommand", command("atomic", "root")),
      );
      assert.equal(
        db
          .prepare(
            "SELECT deleted_at FROM orchestration_v2_projection_threads WHERE thread_id='root'",
          )
          .get().deleted_at,
        deletedAt,
      );
      await until(
        () =>
          db
            .prepare("SELECT title FROM orchestration_v2_projection_threads WHERE thread_id='side'")
            .get().title === "Deleted thread",
        "restarted worker purged side chat",
      );
    });
    return observations;
  } finally {
    await rm(dir, { recursive: true, force: true, maxRetries: 5 });
  }
}
const [official, native] = process.argv.slice(2);
const expected = await exercise(official),
  actual = await exercise(native);
for (const [i, row] of expected.entries()) assert.deepEqual(actual[i], row, row[0]);
assert.equal(actual.length, expected.length);
console.log(
  actual.length +
    " thread deletion observations matched, including atomic side-chat deletion, streams and restart.",
);
