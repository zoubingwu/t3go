// Compare the public lifecycle commands and the thread streams driven by them.
import assert from "node:assert/strict";
import { existsSync } from "node:fs";
import { mkdir, mkdtemp, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { connect, firstFrame, until, withServer } from "./server-fixture.mjs";
import { at, forkThread, thread, runRow, item } from "./thread-fixture.mjs";

import { childTask } from "./native-stop-fixture.mjs";
import { bindSession } from "./provider-session-fixture.mjs";
import { set } from "./queue-fixture.mjs";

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
        const archive = async (id, threadId) => {
          const reply = await c.call("orchestration.dispatchCommand", {
            ...cmd(id, threadId),
            type: "thread.archive",
          });
          note(id, reply);
          return reply;
        };
        for (const tid of ["missing", "deleted", "prior"]) await archive("archive-" + tid, tid);
        childTask(db, "active", "orphan", "busy", "delegate", "waiting", false);
        assert.equal((await archive("archive-busy", "active"))._tag, "Failure");
        await archive("archive-busy", "active");
        runRow(db, "same", "prep", 1, "preparing", null, null);
        runRow(db, "same", "queued", 2, "queued", null, null);
        runRow(db, "same", "live", 3, "running", at, null);
        childTask(db, "same", "queued", "ended", "other", "completed", false);
        item(
          db,
          "same",
          "prep-item",
          0,
          "command_execution",
          { status: "running", input: "Preparing workspace" },
          "prep",
        );
        item(
          db,
          "same",
          "link",
          1,
          "link_request",
          { status: "waiting", reason: "setup", linkStatus: "pending" },
          "live",
        );
        db.exec(
          "UPDATE orchestration_v2_projection_turn_items SET status=json_extract(payload_json,'$.status')",
        );
        bindSession(db, "same", "ready", "ready", false);
        bindSession(db, "same", "failed", "error", false);
        const files = join(dir, "userdata", "attachments");
        const logs = join(dir, "userdata", "logs", "terminals");
        await mkdir(files, { recursive: true });
        await mkdir(logs, { recursive: true });
        const waitingFile = "same-00000000-0000-4000-8000-000000000001",
          sentFile = "same-00000000-0000-4000-8000-000000000002";
        for (const id of [waitingFile, sentFile]) await writeFile(join(files, id + ".png"), id);
        const terminalLog = join(
          logs,
          "terminal_" + Buffer.from("same").toString("base64url") + ".log",
        );
        await writeFile(terminalLog, "history");
        const attachment = {
          type: "image",
          id: waitingFile,
          name: "image.png",
          mimeType: "image/png",
          sizeBytes: 10,
        };
        set(db, "threads", "thread_id", "same", {
          guestShare: {
            id: "share",
            host: "local",
            createdAt: at,
            expiresAt: at,
            guestName: "guest",
            messages: [
              {
                id: "pending",
                status: "pending",
                text: "pending",
                submittedAt: at,
                attachments: [attachment],
              },
              {
                id: "sent",
                status: "sent",
                text: "sent",
                submittedAt: at,
                attachments: [{ ...attachment, id: sentFile }],
              },
            ],
          },
        });
        const shell = c.stream("orchestration.subscribeShell", { requestCompletionMarker: true });
        await until(() => shell.list.some((v) => v.kind === "synchronized"), "shell ready");
        const broken = "archive-invalid-side";
        set(db, "subagents", "subagent_id", "ended", { status: 12 });
        await archive(broken, "root");
        set(db, "subagents", "subagent_id", "ended", { status: "completed" });
        db.exec(
          "CREATE TRIGGER fail_archive BEFORE INSERT ON orchestration_v2_effect_outbox WHEN NEW.effect_type='provider-session.detach' BEGIN SELECT raise(ABORT,'injected archive failure'); END",
        );
        assert.equal((await archive("archive-root", "root"))._tag, "Failure");
        assert.equal(
          db
            .prepare(
              "SELECT archived_at FROM orchestration_v2_projection_threads WHERE thread_id='root'",
            )
            .get().archived_at,
          null,
        );
        db.exec("DROP TRIGGER fail_archive");
        const archivedReply = await archive("archive-root", "root");
        assert.equal(archivedReply._tag, "Success", JSON.stringify(archivedReply));
        await until(
          () => shell.list.filter((v) => v.kind === "thread.removed").length >= 3,
          "shell archive removals",
        );
        note(
          "archive shell",
          shell.list.filter((v) => v.kind === "thread.removed"),
        );
        await archive("archive-root", "root");
        await archive("archive-again", "root");
        const activeIds = () =>
          db
            .prepare(
              "SELECT thread_id FROM orchestration_v2_projection_threads WHERE archived_at IS NULL ORDER BY thread_id",
            )
            .all()
            .map((r) => r.thread_id);
        assert.deepEqual(activeIds(), ["active"]);
        await until(
          () => watch.list.some((v) => v.event?.type === "provider-session.detached"),
          "side chat archive stream",
        );
        note(
          "archived stream",
          watch.list.filter((v) => v.kind === "event" && v.sequence > 3),
        );
        const replay = c.stream("orchestration.subscribeThread", {
          threadId: "same",
          afterSequence: watch.list.find((v) => v.event?.type === "thread.unarchived").sequence,
          requestCompletionMarker: true,
        });
        await until(() => replay.list.some((v) => v.kind === "synchronized"), "archived replay");
        note(
          "archive replay",
          replay.list.filter((v) => v.kind === "event"),
        );
        replay.stop();
        note(
          "archived runs",
          db
            .prepare("SELECT run_id,status FROM orchestration_v2_projection_runs ORDER BY ordinal")
            .all(),
        );
        note(
          "archive effects",
          db
            .prepare(
              "SELECT command_id,thread_id,effect_type,effect_id,payload_json FROM orchestration_v2_effect_outbox WHERE command_id LIKE 'archive-root%' ORDER BY rowid",
            )
            .all()
            .map(({ payload_json, ...r }) => ({ ...r, request: JSON.parse(payload_json) })),
        );
        await until(
          () => !existsSync(join(files, waitingFile + ".png")) && !existsSync(terminalLog),
          "archive removed waiting attachment and terminal history",
        );
        assert.ok(
          existsSync(join(files, sentFile + ".png")),
          "a sent guest message keeps its file",
        );
        assert.equal((await send("undo", "root"))._tag, "Success");
        await until(
          () => shell.list.filter((v) => v.kind === "thread.updated").length >= 3,
          "shell restored",
        );
        note(
          "unarchive shell",
          shell.list.filter((v) => v.kind === "thread.updated"),
        );
        assert.deepEqual(activeIds(), ["active", "later", "root", "same"]);
        note(
          "events",
          db
            .prepare(
              "SELECT sequence,event_id,command_id,stream_id,event_type,metadata_json,payload_json FROM orchestration_events ORDER BY sequence",
            )
            .all()
            .map(({ payload_json, metadata_json, ...r }) => ({
              ...r,
              metadata: JSON.parse(metadata_json),
              payload: JSON.parse(payload_json),
            })),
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
