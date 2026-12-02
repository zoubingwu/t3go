// Owner-side guest decisions over the same paired WebSocket used by the frontend.
import assert from "node:assert/strict";
import { existsSync } from "node:fs";
import { mkdtemp, mkdir, writeFile, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { withServer, connect, firstFrame, until } from "./server-fixture.mjs";
import { thread, at } from "./thread-fixture.mjs";
import { set } from "./queue-fixture.mjs";
const close = "thread.guest-share.close",
  dismiss = "thread.guest-message.dismiss",
  dispatch = "orchestration.dispatchCommand";
const clean = (x) =>
  JSON.parse(
    JSON.stringify(x)
      .replace(/\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z/g, "<time>")
      .replace(/(:command:[^"]+:)[0-9a-f-]{36}"/g, '$1<uuid>"'),
  );

async function run(binary) {
  const dir = await mkdtemp(join(tmpdir(), "t3-guest-commands-")),
    results = [];
  const note = (label, value) => results.push([label, clean(value)]);
  try {
    await withServer(binary, dir, async (db, get, auth) => {
      const c = await connect(auth);
      try {
        const call = async (type, id, threadId, extra = {}) => {
          const reply = await c.call(dispatch, { type, commandId: id, threadId, ...extra });
          note(id, reply);
          return reply;
        };
        for (const id of ["shared", "empty", "archived", "deleted", "damaged"]) thread(db, id);
        for (const [id, key, col] of [
          ["archived", "archivedAt", "archived_at"],
          ["deleted", "deletedAt", "deleted_at"],
        ]) {
          set(db, "threads", "thread_id", id, { [key]: at });
          db.prepare(
            "UPDATE orchestration_v2_projection_threads SET " + col + "=? WHERE thread_id=?",
          ).run(at, id);
        }
        set(db, "threads", "thread_id", "damaged", { title: false });
        for (const op of [close, dismiss]) {
          for (const id of ["missing", "damaged", "deleted", "empty", "archived"]) {
            await call(op, id + op, id, { guestMessageId: "absent" });
          }
        }
        await call(dismiss, "bad-id", "empty", { guestMessageId: 3 });
        const scopes = db.prepare("SELECT scopes FROM auth_sessions").get().scopes;
        db.exec(`UPDATE auth_sessions SET scopes='["orchestration:read"]'`);
        for (const type of [close, dismiss])
          note(
            "read-only " + type,
            await firstFrame(auth, dispatch, {
              type,
              threadId: "empty",
              commandId: "forbidden",
              guestMessageId: "x",
            }),
          );
        db.prepare("UPDATE auth_sessions SET scopes=?").run(scopes);
        const files = join(dir, "userdata", "attachments");
        await mkdir(files, { recursive: true });
        const file = (i) => ({
          type: "image",
          id: "shared-00000000-0000-4000-8000-" + String(i).padStart(12, "0"),
          name: i + ".png",
          mimeType: "image/png",
          sizeBytes: 1,
        });
        const stored = (i) => join(files, file(i).id + ".png");
        for (const i of [1, 2, 3, 4]) await writeFile(stored(i), "x");
        const msg = (id, status, attachments = []) => ({
          id,
          status,
          text: id,
          submittedAt: at,
          attachments,
        });
        const share = {
          id: "share",
          host: "local",
          createdAt: at,
          expiresAt: "2000-01-01T00:00:00.000Z",
          guestName: "reader",
          messages: [
            msg("first", "pending", [file(1), file(2), file(4)]),
            ...Array.from({ length: 23 }, (_, i) => msg("old-" + i, "sent")),
            msg("keep", "sent", [file(4)]),
            msg("next", "pending", [file(2), file(3)]),
          ],
        };
        set(db, "threads", "thread_id", "archived", {
          guestShare: { ...share, messages: [msg("awaiting", "pending")] },
        });
        assert.equal(
          (await call(dismiss, "dismiss-archived", "archived", { guestMessageId: "awaiting" }))
            ._tag,
          "Success",
        );
        assert.equal(
          db
            .prepare(
              "SELECT json_extract(payload_json,'$.guestShare.messages[0].status') AS status FROM orchestration_v2_projection_threads WHERE thread_id='archived'",
            )
            .get().status,
          "dismissed",
        );
        await call(dismiss, "repeat-archived", "archived", { guestMessageId: "awaiting" });
        await call(close, "close-archived", "archived");
        set(db, "threads", "thread_id", "shared", { guestShare: share });
        const watch = c.stream("orchestration.subscribeThread", {
          threadId: "shared",
          requestCompletionMarker: true,
        });
        await until(() => watch.list.some((v) => v.kind === "synchronized"), "initial snapshot");
        const shareOf = () =>
          JSON.parse(
            db
              .prepare(
                "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id='shared'",
              )
              .get().payload_json,
          ).guestShare;
        db.exec(
          "CREATE TRIGGER abort_drop BEFORE INSERT ON orchestration_v2_effect_outbox WHEN NEW.effect_type='attachment.cleanup' BEGIN SELECT raise(ABORT,'injected cleanup failure'); END",
        );
        assert.equal(
          (await call(dismiss, "dismiss-first", "shared", { guestMessageId: "first" }))._tag,
          "Failure",
        );
        assert.equal(shareOf().messages.length, 26);
        assert.ok(existsSync(stored(1)));
        db.exec("DROP TRIGGER abort_drop");
        const duplicate = () =>
          call(dismiss, "dismiss-first", "shared", { guestMessageId: "first" });
        const [first, second] = await Promise.all([duplicate(), duplicate()]);
        assert.equal(first._tag, "Success");
        assert.deepEqual(second, first);
        assert.equal(shareOf().messages.length, 21);
        await until(() => !existsSync(stored(1)), "dismissed attachment cleanup");
        for (const i of [2, 3, 4]) assert.ok(existsSync(stored(i)));
        await call(dismiss, "dismiss-first", "shared", { guestMessageId: "first" });
        await call(dismiss, "again", "shared", { guestMessageId: "first" });
        await call(dismiss, "again", "shared", { guestMessageId: "next" });
        await call(dismiss, "nonpending", "shared", { guestMessageId: "keep" });
        await call(dismiss, "absent", "shared", { guestMessageId: "other" });
        await call(close, "close", "shared");
        await until(
          () => !existsSync(stored(2)) && !existsSync(stored(3)),
          "closed share attachments",
        );
        assert.ok(existsSync(stored(4)));
        assert.equal(shareOf(), null);
        await call(close, "close", "shared");
        await call(close, "already-closed", "shared");
        await until(
          () =>
            watch.list.filter((v) => v.event?.type === "thread.guest-share-updated").length === 2,
          "guest stream",
        );
        note(
          "events",
          watch.list.filter((v) => v.kind === "event"),
        );
        note(
          "effects",
          db
            .prepare(
              "SELECT effect_id,command_id,effect_type,payload_json FROM orchestration_v2_effect_outbox WHERE effect_type='attachment.cleanup' ORDER BY rowid",
            )
            .all()
            .map(({ payload_json, ...r }) => ({ ...r, request: JSON.parse(payload_json) })),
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
      note(
        "restart",
        await firstFrame(auth, dispatch, { type: close, commandId: "close", threadId: "shared" }),
      ),
    );
    return results;
  } finally {
    await rm(dir, { recursive: true, force: true, maxRetries: 5 });
  }
}
const [reference, go] = process.argv.slice(2);
const expected = await run(reference),
  actual = await run(go);
for (const [i, row] of expected.entries()) assert.deepEqual(actual[i], row, row[0]);
assert.equal(actual.length, expected.length);
console.log(actual.length + " guest share command, stream, file and receipt observations matched.");
