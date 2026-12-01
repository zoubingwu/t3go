// Compare the public command, both client streams, and the database shared across restarts.
import assert from "node:assert/strict";
import { mkdtemp, mkdir, rm } from "node:fs/promises";
import path from "node:path";
import os from "node:os";
import { setTimeout as delay } from "node:timers/promises";
import { firstFrame, withServer, connect, until } from "./server-fixture.mjs";
import { thread, runRow, item, at } from "./thread-fixture.mjs";
const bins = process.argv.slice(2, 4).map((p) => path.resolve(p));
assert.equal(bins.length, 2);
const base = await mkdtemp(path.join(os.tmpdir(), "t3-visits-"));
const expected = new Map(),
  day = 86400000;
const record = (i, key, v) => {
  if (i === 0) expected.set(key, structuredClone(v));
  else assert.deepEqual(structuredClone(v), expected.get(key), key);
};
try {
  for (const [i, bin] of bins.entries()) {
    const dir = path.join(base, String(i));
    await mkdir(dir);
    await withServer(bin, dir, async (db, http, client) => {
      const { capabilities } = await (
        await http("/.well-known/t3/environment")
      ).json();
      assert.equal(capabilities.threadVisitedTracking, true);
      const t = "thread",
        cmd = (id, patch = {}) => ({
          type: "thread.visit",
          threadId: t,
          commandId: id,
          visitedAt: at,
          ...patch,
        });
      for (const id of [
        t,
        "two",
        "archived",
        "deleted",
        "concurrent",
        "decay",
        "race",
        "held",
        "cancelled",
        "compact",
      ])
        thread(db, id);
      const current = (id) =>
        JSON.parse(
          db
            .prepare(
              "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id=?",
            )
            .get(id).payload_json,
        );
      const set = (id, v) =>
        db
          .prepare(
            "UPDATE orchestration_v2_projection_threads SET payload_json=? WHERE thread_id=?",
          )
          .run(JSON.stringify({ ...current(id), ...v }), id);
      const events = (id) =>
        db
          .prepare(
            "SELECT sequence,event_id,occurred_at,event_type,metadata_json,payload_json FROM orchestration_events WHERE command_id=? ORDER BY sequence",
          )
          .all(id);
      for (const [id, column, field] of [
        ["archived", "archived_at", "archivedAt"],
        ["deleted", "deleted_at", "deletedAt"],
      ]) {
        db.prepare(
          "UPDATE orchestration_v2_projection_threads SET " +
            column +
            "=? WHERE thread_id=?",
        ).run(at, id);
        set(id, { [field]: at });
      }
      const socket = await connect(client),
        viewer = await connect(client);
      const labels = new Map();
      const normalize = (v) =>
        JSON.parse(
          JSON.stringify(v, (k, x) =>
            k === "event_id" ||
            (k === "id" &&
              typeof x === "string" &&
              x.startsWith("event:thread:"))
              ? x.replace(/[a-f0-9-]{36}$/, "<event>")
              : typeof x === "number" && labels.has(x)
                ? labels.get(x)
                : k === "occurredAt"
                  ? "<event time>"
                  : x,
          ),
        );
      const send = async (body, label = body.commandId) => {
        await delay(3);
        const response = await socket.call(
          "orchestration.dispatchCommand",
          body,
        );
        record(i, label + " reply", response);
        const row = db
          .prepare(
            "SELECT aggregate_kind,aggregate_id,result_sequence,status,error,command_type FROM orchestration_command_receipts WHERE command_id=?",
          )
          .get(body.commandId);
        record(i, label + " receipt", row ?? null);
        const ev = events(body.commandId);
        if (ev.length) {
          const [e] = ev;
          assert.equal(ev.length, 1);
          assert.match(e.event_id, /[a-f0-9-]{36}$/);
          const ms = Date.parse(e.occurred_at);
          assert(Number.isFinite(ms));
          if (!labels.has(ms)) labels.set(ms, body.commandId);
          record(i, label + " event", [
            e.sequence,
            e.event_type,
            JSON.parse(e.metadata_json),
            normalize(JSON.parse(e.payload_json)),
          ]);
        }
        return response;
      };
      try {
        const shell = viewer.stream("orchestration.subscribeShell", {
          requestCompletionMarker: true,
        });
        const detail = viewer.stream("orchestration.subscribeThread", {
          threadId: t,
          requestCompletionMarker: true,
          acceptBoundedSnapshot: true,
        });
        await until(
          () =>
            shell.list.some((x) => x.kind === "synchronized") &&
            detail.list.some((x) => x.kind === "synchronized"),
          "initial snapshots",
        );
        const first = await send(
          cmd("first", {
            visitedAt: "2027-01-10T08:00:00+08:00",
            opened: true,
            searchQuery: " ‘Café    ς Ｘ  ☕️’ ",
          }),
        );
        const ms = Date.parse(events("first")[0].occurred_at);
        let state = current(t);
        assert.equal(state.updatedAt, at);
        assert.equal(state.lastVisitedAt, at);
        assert.deepEqual(state.opens, {
          openedAt: ms,
          score: 1,
          picks: [{ query: "cafe σ x ☕️", at: ms }],
        });
        await until(
          () =>
            shell.list.some((x) => x.kind === "thread.updated") &&
            detail.list.some((x) => x.kind === "event"),
          "live visit",
        );
        record(
          i,
          "shell delta",
          normalize(shell.list.find((x) => x.kind === "thread.updated")),
        );
        record(
          i,
          "thread delta",
          normalize(detail.list.find((x) => x.kind === "event")),
        );
        await send(
          cmd("first", { visitedAt: "2010-01-01", searchQuery: "changed" }),
          "accepted replay",
        );
        await send(cmd("stale", { visitedAt: "2001-01-01", opened: false }));
        assert.equal(events("stale").length, 0);
        await send(
          cmd("first", { type: "thread.mark-unread" }),
          "different type same thread",
        );
        await send(cmd("first", { threadId: "two" }), "cross thread");
        const recent = viewer.stream("orchestration.subscribeThread", {
          threadId: t,
          afterSequence: first.value.sequence,
          requestCompletionMarker: true,
        });
        await until(() => recent.list.length, "current cursor");
        record(i, "current cursor", recent.list);
        recent.stop();
        const sameShell = await send(cmd("reopen", { opened: true }));
        await until(
          () =>
            detail.list.some((x) => x.sequence === sameShell.value.sequence),
          "reopen detail event",
        );
        await delay(180);
        record(
          i,
          "duplicate shell suppressed",
          shell.list.filter((x) => x.kind === "thread.updated").length,
        );
        assert.equal(
          shell.list.filter((x) => x.kind === "thread.updated").length,
          1,
        );

        for (const [j, query] of [
          "two",
          "ﬁlename ’ now",
          "TWO",
          "x".repeat(31) + "🧪",
          "a".repeat(32) + "🧪",
          "“  ”",
        ].entries()) {
          await send(
            cmd("pick" + j, {
              visitedAt: "2000-02-01",
              opened: true,
              searchQuery: query,
            }),
          );
          state = current(t);
          assert.equal(state.opens.openedAt, ms);
          assert.equal(state.opens.score, 1);
          assert(state.opens.picks.length <= 3);
        }
        const replay = viewer.stream("orchestration.subscribeThread", {
          threadId: t,
          afterSequence: first.value.sequence,
          requestCompletionMarker: true,
        });
        await until(
          () => replay.list.some((x) => x.kind === "synchronized"),
          "replay",
        );
        record(i, "event replay", normalize(replay.list));
        replay.stop();
        const rejected = await send(
          cmd("invalid", { visitedAt: "outside time" }),
        );
        assert.equal(rejected._tag, "Failure");
        await send(cmd("invalid"), "rejected replay");
        await send(cmd("gone", { threadId: "missing" }));
        await send(cmd("deleted", { threadId: "deleted" }));
        await send(cmd("archived", { threadId: "archived" }));
        await until(
          () => shell.list.some((x) => x.kind === "thread.removed"),
          "archived shell update",
        );
        record(
          i,
          "archived shell",
          shell.list.find((x) => x.kind === "thread.removed"),
        );
        const bad = [
          { visitedAt: null },
          { visitedAt: undefined },
          { opened: "yes" },
          { searchQuery: 0 },
          { searchQuery: "🧪".repeat(101) },
          { threadId: "  " },
          { commandId: "  " },
        ];
        for (const [j, v] of bad.entries()) {
          const r = await send(cmd("bad" + j, v), "invalid input " + j);
          assert.equal(r.cause[0]._tag, "Die");
        }
        await send(
          cmd("nullable", {
            visitedAt: "2027-01-11",
            opened: null,
            searchQuery: null,
          }),
        );
        thread(db, "dates");
        for (const [j, visitedAt] of [
          "2029",
          "2029-02",
          "2029-02-31",
          "2029-03-04T01:02",
          "2029-03-04T01:02:03.456789+0530",
          "2029-03-04T24:00:00",
          "2029-03-04T24:00:00.0001",
          "2029-03-04T00:00:00+24:00",
          "+010000-01-01",
          "-000001-01-01",
          "+275760-09-14",
          "11/30/2028",
          "2030-01-00",
          "Tue, 01 Dec 2026 14:00:00 GMT",
        ].entries()) {
          set("dates", { lastVisitedAt: null });
          await send(cmd("date" + j, { threadId: "dates", visitedAt }));
        }
        for (const [j, failure] of [
          {
            class: "usage_limit",
            message: "quota",
            code: null,
            retryable: null,
          },
          { class: "usage_limit", message: "malformed" },
          { class: "unknown", message: "other", code: null, retryable: null },
        ].entries()) {
          const id = "limit" + j;
          thread(db, id);
          runRow(db, id, id + "-failed", 1, "failed", at, at);
          runRow(db, id, id + "-queued", 2, "queued", null, null);
          item(
            db,
            id,
            id + "-error",
            1,
            "error",
            { status: "failed", failure },
            id + "-failed",
          );
          db.prepare(
            "UPDATE orchestration_v2_projection_turn_items SET status='failed' WHERE turn_item_id=?",
          ).run(id + "-error");
          await send(cmd(id, { threadId: id, type: "thread.mark-unread" }));
          assert.equal(
            current(id).lastVisitedAt,
            j === 0 ? "2027-01-09T23:59:59.999Z" : null,
          );
        }
        await send(cmd("no-run", { type: "thread.mark-unread" }));
        runRow(db, t, "last", 1, "completed", at, at);
        for (const [j, snooze] of [
          "2000-03-03T01:02:03.000Z",
          "2099-03-03T01:02:03.000Z",
        ].entries()) {
          set(t, {
            snoozedUntil: snooze,
            snoozedAt: at,
            lastSnoozeWakeAt: null,
          });
          await send(cmd("unread" + j, { type: "thread.mark-unread" }));
          const state = current(t);
          assert.equal(state.lastVisitedAt, "2027-01-09T23:59:59.999Z");
          assert.equal(state.snoozedUntil, j ? snooze : null);
          assert.equal(state.lastSnoozeWakeAt, j ? null : snooze);
          assert.equal(state.updatedAt, at);
        }
        for (const id of ["held", "cancelled", "compact"]) {
          runRow(db, id, id + "-done", 1, "completed", at, at);
          runRow(
            db,
            id,
            id + "-new",
            2,
            id === "held"
              ? "queued"
              : id === "compact"
                ? "completed"
                : "cancelled",
            null,
            id === "held" ? null : "2027-01-09T00:00:00.000Z",
          );
          if (id === "held")
            db.exec(
              "UPDATE orchestration_v2_projection_runs SET payload_json=json_set(payload_json,'$.queueHeld',json('true')) WHERE run_id='held-new'",
            );
          if (id === "compact")
            db.prepare(
              "INSERT INTO orchestration_v2_projection_messages(message_id,thread_id,role,streaming,created_at,updated_at,payload_json) VALUES('msgcompact-new','compact','user',0,?,?,?)",
            ).run(
              at,
              at,
              JSON.stringify({
                text: "  /COMPACT  ",
                attachments: [],
                createdBy: "agent",
                creationSource: "server",
              }),
            );
          await send(
            cmd("unread-" + id, { threadId: id, type: "thread.mark-unread" }),
          );
          assert.equal(current(id).lastVisitedAt, "2027-01-09T23:59:59.999Z");
        }
        const old = Date.now() - 14 * day;
        set("decay", {
          opens: {
            openedAt: old,
            score: 2,
            picks: [
              { query: "kept", at: old },
              { query: "expired", at: old - 8 * day },
            ],
          },
        });
        const decayed = await socket.call(
          "orchestration.dispatchCommand",
          cmd("decay", {
            threadId: "decay",
            opened: true,
            searchQuery: "kept",
          }),
        );
        assert.equal(decayed._tag, "Success");
        state = current("decay");
        assert(
          Math.abs(
            state.opens.score -
              (1 + 2 * 2 ** (-(state.opens.openedAt - old) / (14 * day))),
          ) < 1e-12,
        );
        assert.deepEqual(state.opens.picks, [
          { query: "kept", at: state.opens.openedAt },
        ]);
        record(i, "decay score", Math.round(state.opens.score * 100));
        set("decay", { opens: { score: "old format" } });
        await send(
          cmd("corrupt-opens", {
            threadId: "decay",
            opened: true,
            searchQuery: "restored",
          }),
        );
        assert.equal(current("decay").opens.score, 1);
        for (const [stage, table, action] of [
          ["event", "orchestration_events", "INSERT"],
          ["projection", "orchestration_v2_projection_threads", "UPDATE"],
          ["receipt", "orchestration_command_receipts", "INSERT"],
        ]) {
          const body = cmd("retry-" + stage, {
            threadId: "two",
            visitedAt: "2030-01-01",
            opened: true,
            searchQuery: stage,
          });
          const before = current("two");
          db.exec(
            "CREATE TRIGGER fail_write BEFORE " +
              action +
              " ON " +
              table +
              " BEGIN SELECT RAISE(ABORT,'read-state fixture'); END",
          );
          try {
            assert.equal(
              (await send(body, "failure " + stage))._tag,
              "Failure",
            );
            assert.deepEqual(current("two"), before);
          } finally {
            db.exec("DROP TRIGGER fail_write");
          }
          await send(body, "retry " + stage);
        }
        const replies = await Promise.all(
          Array.from({ length: 12 }, (_, j) =>
            (j % 2 ? viewer : socket).call(
              "orchestration.dispatchCommand",
              cmd("same", { threadId: "race", opened: true }),
            ),
          ),
        );
        assert(
          replies.every(
            (x) =>
              x._tag === "Success" &&
              x.value.sequence === replies[0].value.sequence,
          ),
        );
        assert.equal(events("same").length, 1);
        record(i, "concurrent duplicates", current("race").opens.score);
        await Promise.all(
          Array.from({ length: 8 }, (_, j) =>
            (j % 2 ? viewer : socket).call(
              "orchestration.dispatchCommand",
              cmd("forward-" + j, {
                threadId: "concurrent",
                visitedAt: "2030-01-0" + (8 - j),
              }),
            ),
          ),
        );
        assert.equal(
          current("concurrent").lastVisitedAt,
          "2030-01-08T00:00:00.000Z",
        );
        for (const kind of ["event", "noop", "rejected"]) {
          const id = "project-" + kind;
          db.prepare(
            "INSERT INTO orchestration_command_receipts(command_id,aggregate_kind,aggregate_id,accepted_at,result_sequence,status,command_type) VALUES(?,'project','p',?,0,'accepted','project.create')",
          ).run(id, at);
          const before = current(t);
          await send(
            cmd(
              id,
              kind === "rejected"
                ? { threadId: "deleted" }
                : { opened: kind === "event", visitedAt: "2001-01-01" },
            ),
          );
          assert.deepEqual(current(t), before);
          assert.equal(events(id).length, 0);
        }
        // Keep corrupt rows out of live shell snapshots and repair before restarting.
        const brokenThread = "broken-row";
        thread(db, brokenThread);
        for (const [j, bad] of [
          "{broken",
          JSON.stringify({ ...current(brokenThread), title: undefined }),
        ].entries()) {
          const row = current(brokenThread);
          const write = db.prepare(
            "UPDATE orchestration_v2_projection_threads SET payload_json=? WHERE thread_id=?",
          );
          write.run(bad, brokenThread);
          try {
            await send(cmd("broken" + j, { threadId: brokenThread }));
          } finally {
            write.run(JSON.stringify(row), brokenThread);
          }
          await send(
            cmd("broken" + j, { threadId: brokenThread }),
            "repaired " + j,
          );
        }
        db.prepare(
          "UPDATE orchestration_command_receipts SET error=NULL WHERE command_id='broken0'",
        ).run();
        await send(cmd("broken0"), "old rejection without detail");
        const scopes = db
          .prepare(
            "SELECT scopes FROM auth_sessions WHERE revoked_at IS NULL LIMIT 1",
          )
          .get().scopes;
        db.exec("UPDATE auth_sessions SET scopes='[\"orchestration:read\"]'");
        try {
          record(
            i,
            "restricted",
            await firstFrame(
              client,
              "orchestration.dispatchCommand",
              cmd("unauthorized"),
            ),
          );
          assert.equal(events("unauthorized").length, 0);
        } finally {
          db.prepare("UPDATE auth_sessions SET scopes=?").run(scopes);
        }
      } finally {
        viewer.close();
        socket.close();
      }
    });
    await withServer(bin, dir, async (db, _, c) => {
      const q = await firstFrame(c, "orchestration.dispatchCommand", {
        type: "thread.visit",
        threadId: "thread",
        commandId: "first",
        visitedAt: "broken",
      });
      record(i, "restart accepted", q);
      record(
        i,
        "restart rejection",
        await firstFrame(c, "orchestration.dispatchCommand", {
          type: "thread.visit",
          threadId: "two",
          commandId: "invalid",
          visitedAt: at,
        }),
      );
      const thread = JSON.parse(
        db
          .prepare(
            "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id='thread'",
          )
          .get().payload_json,
      );
      record(i, "restart thread", [
        thread.lastVisitedAt,
        thread.opens.score,
        thread.opens.picks.map((p) => p.query),
      ]);
    });
  }
  console.log(
    expected.size +
      " matching read-state command, stream, receipt and persistence observations",
  );
} finally {
  await rm(base, { recursive: true, force: true });
}
