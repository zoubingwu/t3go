// Drive conversation Find through the released RPC client protocol on both binaries.
import assert from "node:assert/strict";
import { mkdtemp, mkdir, rm } from "node:fs/promises";
import { setTimeout as delay } from "node:timers/promises";
import os from "node:os";
import path from "node:path";
import { connect, firstFrame, until, withServer } from "./server-fixture.mjs";
import { at, thread, item, runRow } from "./thread-fixture.mjs";

const [official, native] = process.argv.slice(2);
const root = await mkdtemp(path.join(os.tmpdir(), "t3-find-"));
function seed(db) {
  thread(db, "a");
  runRow(db, "a", "r", 1, "completed", at, at);
  runRow(db, "a", "embed", 2, "completed", at, at);
  runRow(db, "a", "rolled", 3, "rolled_back", at, at);
  thread(db, "waiting");
  runRow(db, "waiting", "queue", 1, "queued", null, null);
  let ordinal = 0;
  function msg(id, text, extras = {}, run = "r", kind = "assistant_message") {
    item(
      db,
      "a",
      "turn-" + id,
      ++ordinal,
      kind,
      {
        messageId: id,
        text,
        ...(kind === "user_message"
          ? { attachments: [], createdBy: "user", creationSource: "web", inputIntent: "turn_start" }
          : { streaming: false }),
        ...extras,
      },
      run,
    );
  }
  msg("user", "Check **the build**\nNext line", {}, "r", "user_message");
  msg(
    "assistant",
    "check the build twice: check the build\nnow.\n\nOther paragraph.\n\nΣς İ Don’t CAFÉ \u4f60\u597d\u4f60\u597d aaa",
  );
  msg(
    "link",
    "[documentation](https://hidden.example/needle) [local](src/main.ts#L42-L64) [other](/elsewhere/src/main.ts) Use $test-t3-app now.",
  );
  msg("prose", "Read /tmp/unique.ts:55, then follow the checklist.");
  msg("insight", "★ Insight ─────\nVisible insight body.\n─────");
  msg("alert", "> [!WARNING]\r> Slow build.");
  msg("example", "```text\n★ Insight ─────\n/tmp/unique.ts:55\n─────\n```");
  msg("raw", "Look at <em>this phrase</em>, and <script>invisible</script>.");
  msg("tilde", "Leave ~typed~ and ~~removed~~", {}, "r", "user_message");
  msg("raw-user", "This <b>raw</b> string", {}, "r", "user_message");
  msg("chip", "start[don't search me](t3-context://v1/file/f1)end", {}, "r", "user_message");
  msg(
    "placeholder",
    "Ultrathink: [User attached one or more files without additional text. Respond using the conversation context and the attached files.]",
    {},
    "r",
    "user_message",
  );
  msg("empty", "");
  msg("streaming", "", { streaming: true });
  msg("blank-hidden", "", {}, "embed");
  item(
    db,
    "a",
    "card",
    ++ordinal,
    "dynamic_tool",
    {
      toolName: "html_render",
      input: {},
      output: { htmlRender: { attachmentId: "visual", title: "Result", height: 120 } },
    },
    "embed",
  );
  for (const [id, run] of [
    ["folded", "r"],
    ["separate", "embed"],
  ]) {
    item(
      db,
      "a",
      "ask-" + id,
      ++ordinal,
      "user_input_request",
      {
        requestId: id,
        questions: [],
        questionAnswer: { requestId: id, answers: {}, attachmentsByQuestionId: {} },
      },
      "r",
    );
    msg("async-answer:" + id, id + " answer", {}, run, "user_message");
  }
  item(
    db,
    "waiting",
    "queued",
    1,
    "user_message",
    {
      messageId: "queued",
      text: "waiting query",
      inputIntent: "queued_turn",
      attachments: [],
      createdBy: "user",
      creationSource: "web",
    },
    "queue",
  );
  msg("hidden", "should be rolled back", {}, "rolled");
  item(
    db,
    "a",
    "plan",
    ++ordinal,
    "proposed_plan",
    {
      planId: "plan",
      markdown: "# Check the build\n## Summary\nShip it\n\nUse $test-t3-app now",
      streaming: false,
    },
    "r",
  );
  msg(
    "picture",
    '<picture><source media="(prefers-color-scheme: dark)" srcset="/workspace/notes.ts#L42-L64"><img src="/workspace/screenshot.png" alt="notes"></picture>',
  );
  for (let i = 0; i < 25; i++) msg("row" + i, "repeated anchor " + i);
  thread(db, "fork", { type: "run", threadId: "a", runId: "r" }, false, ["r"]);
  thread(db, "long-scan");
  for (let i = 0; i < 150; i++)
    item(db, "long-scan", "old-" + i, i, "assistant_message", {
      messageId: i === 12 || i === 128 ? "duplicate" : "document-" + i,
      text: "measure ".repeat(i === 149 ? 3000 : 1),
      streaming: false,
    });
  thread(db, "bad");
  item(db, "bad", "b1", 1, "assistant_message", {
    messageId: "b1",
    text: "matching first",
    streaming: false,
  });
  item(db, "bad", "b2", 2, "assistant_message", { messageId: "b2", text: "broken", streaming: 7 });
}
async function exercise(binary, dir) {
  await mkdir(dir);
  const results = await withServer(binary, dir, async (db, _, auth) => {
    const c = await connect(auth),
      out = [];
    try {
      const created = await c.call("projects.mutate", {
        type: "project.create",
        commandId: "p",
        projectId: "p",
        title: "Find",
        workspaceRoot: dir,
      });
      assert.equal(created._tag, "Success");
      db.exec(
        "UPDATE projection_projects SET workspace_root='/work/e2e-root' WHERE project_id='p'",
      );
      seed(db);
      const stream = async (p, expected) => {
        const sub = c.stream("orchestration.searchThreadStream", { threadId: "a", ...p });
        await until(() => sub.exit(), "finite search stream");
        const value = [sub.list, sub.exit(), sub.chunks()];
        if (expected !== undefined) assert.equal(sub.list.length, expected, JSON.stringify(p));
        out.push([p, value]);
        return sub.list.at(-1);
      };
      const call = async (p, total) => {
        const res = await c.call("orchestration.searchThread", { threadId: "a", ...p });
        if (total !== undefined) {
          assert.equal(res._tag, "Success", JSON.stringify(res));
          assert.equal(res.value.totalMatches, total, JSON.stringify(p));
        }
        out.push([p, res]);
        return res.value;
      };
      db.exec("ALTER TABLE orchestration_v2_projection_turn_items RENAME TO missing_find_items");
      try {
        await call({ query: "missing table before first scan" });
      } finally {
        db.exec("ALTER TABLE missing_find_items RENAME TO orchestration_v2_projection_turn_items");
      }
      await stream({ query: "Check the build" }, 2);
      await stream({ query: "Check the build" }, 1);
      await stream({ query: "CHECK THE BUILD", start: { entryId: "assistant", occurrence: 1 } }, 2);
      await stream({ query: "check the build", offset: -1 }, 1);
      await stream({ query: "check the build", index: 100 }, 1);
      await stream({ query: "unfindable" }, 1);
      const manual = c.stream(
        "orchestration.searchThreadStream",
        { threadId: "a", query: "Check" },
        false,
      );
      await until(() => manual.list.length, "first chunk without Ack");
      await delay(150);
      out.push(["before Ack", manual.chunks(), Boolean(manual.exit())]);
      await stream({ query: "Check" });
      manual.ack();
      await until(() => manual.list.length === 2, "second chunk");
      await delay(100);
      out.push(["before final Ack", Boolean(manual.exit())]);
      manual.ack();
      await until(() => manual.exit(), "end of manual stream");
      for (const [q, total] of [
        ["check the build", 4],
        ["Next line", 1],
        ["build next", 0],
        ["build now", 1],
        ["now. Other", 0],
        ["ΣΣ", 1],
        ["i don’t", 1],
        ["DON'T", 1],
        ["cafe", 0],
        ["café", 1],
        ["\u4f60\u597d", 2],
        ["aa", 1],
        ["documentation", 1],
        ["hidden.example", 0],
        ["local main.ts", 1],
        ["e2e-root/src", 1],
        ["L42–64", 1],
        ["this phrase", 1],
        ["invisible", 0],
        ["<b>raw</b>", 1],
        ["don't search me", 0],
        ["startend", 0],
        ["User attached", 0],
        ["empty response", 1],
        ["should be rolled", 0],
        ["Ship it", 1],
        ["Summary", 0],
        ["$test-t3-app", 2],
      ])
        await call({ query: q }, total);
      for (const [q, n] of [
        ["unique.ts · L55", 1],
        ["/tmp/unique.ts", 1],
        ["★ Insight", 1],
        ["visible insight body", 1],
        ["[!WARNING]", 0],
        ["Slow build", 1],
        ["~typed~", 1],
        ["~~removed~~", 0],
        ["folded answer", 0],
        ["separate answer", 1],
      ])
        await call({ query: q }, n);
      await call({ threadId: "waiting", query: "waiting query" }, 0);
      for (const options of [
        { index: 0 },
        { index: 130 },
        { index: 3060 },
        { start: { entryId: "duplicate", occurrence: 0 } },
        { offset: -1 },
      ])
        await call({ threadId: "long-scan", query: "measure", ...options }, 3149);
      const skill = [{ name: "test-t3-app", displayName: "App Testing" }];
      await call({ query: "App Testing", skills: skill }, 1);
      await call({ query: "$test-t3-app", skills: skill }, 1);
      await call({ query: "notes.ts", theme: "dark" }, 1);
      await call({ query: "notes.ts", theme: "light" }, 0);
      for (const index of [0, 1, 8, 12, 16, 24, 25, 999]) {
        const res = await call({ query: "anchor", index }, 25);
        assert.equal(res.navigation.length, 17);
      }
      for (const entryId of ["user", "row0", "row20", "row24", "absent"])
        for (const offset of [-26, -1, 0, 1, 26])
          await call({ query: "anchor", start: { entryId, occurrence: 2 }, offset }, 25);
      await call({ threadId: "fork", query: "check the build" }, 4);
      for (let i = 0; i < 8; i++) await call({ query: "expire" + i }, 0);
      await stream({ query: "anchor" }, 2);
      await stream({ threadId: "bad", query: "matching first" }, 1);
      await call({ threadId: "bad", query: "broken" });
      for (const p of [
        { threadId: "absent", query: "q" },
        { threadId: " " },
        { theme: "bad" },
        { query: " " },
        { query: "🫠".repeat(101) },
        { skills: null },
        { skills: [null] },
        { skills: [{}] },
        { skills: [{ name: "q", displayName: null }] },
        { start: null },
        { start: { entryId: " ", occurrence: 0 } },
        { start: { entryId: "x", occurrence: -1 } },
        { index: null },
        { index: -1 },
        { index: 0.2 },
        { offset: 1e16 },
      ])
        await call({ query: "absent", ...p });
      const revision = (n) =>
        db
          .prepare(`INSERT INTO orchestration_events
    (event_id,aggregate_kind,stream_id,stream_version,event_type,occurred_at,actor_kind,payload_json,metadata_json,application_event_version)
    VALUES (?,'thread','a',?,'turn-item.updated',?,'system','{}','{}',2)`)
          .run("find-revision-" + n, n, at);
      const cancel = c.stream(
        "orchestration.searchThreadStream",
        { threadId: "a", query: "repeated anchor" },
        false,
      );
      await until(() => cancel.list.length, "match before interrupt");
      cancel.stop();
      const interrupted = await until(() => cancel.exit(), "Find interrupt");
      assert.equal(interrupted.cause[0]._tag, "Interrupt");
      out.push(["interrupt", cancel.list, interrupted.cause[0]._tag]);
      await stream({ query: "repeated anchor" }, 2);
      const pinned = c.stream(
        "orchestration.searchThreadStream",
        { threadId: "a", query: "CHECK" },
        false,
      );
      await until(() => pinned.list.length, "pinned Find snapshot");
      await call({ threadId: "fork", query: "fresh" }, 0);
      db.exec("BEGIN IMMEDIATE");
      try {
        db.exec(
          "UPDATE orchestration_v2_projection_turn_items SET payload_json=json_set(payload_json,'$.text','fresh fresh') WHERE turn_item_id='turn-assistant'",
        );
        revision(1);
        const parallel = await Promise.all(
          Array.from({ length: 6 }, () =>
            c.call("orchestration.searchThread", { threadId: "fork", query: "fresh" }),
          ),
        );
        for (const res of parallel) assert.equal(res.value.totalMatches, 0);
        out.push(["readers during write", parallel]);
        db.exec("COMMIT");
      } catch (e) {
        if (db.isTransaction) db.exec("ROLLBACK");
        throw e;
      }
      pinned.ack();
      await until(() => pinned.list.length === 2, "final result from original snapshot");
      pinned.ack();
      await until(() => pinned.exit(), "end of original snapshot");
      out.push(["pinned", pinned.list, pinned.exit()]);
      await stream({ threadId: "fork", query: "fresh" }, 2);
      await call({ threadId: "fork", query: "fresh" }, 2);
      db.exec(
        "UPDATE orchestration_v2_projection_threads SET archived_at='2020' WHERE thread_id='a'",
      );
      await call({ query: "fresh" }, 2);
      db.exec("UPDATE projection_projects SET workspace_root='/elsewhere' WHERE project_id='p'");
      await call({ query: "e2e-root/src" }, 0);
      const scopes = db.prepare("SELECT scopes FROM auth_sessions LIMIT 1").get().scopes;
      db.exec("UPDATE auth_sessions SET scopes='[]'");
      try {
        for (const tag of ["orchestration.searchThread", "orchestration.searchThreadStream"]) {
          const denied = await firstFrame(auth, tag, { threadId: "a", query: "fresh" });
          assert.equal(denied.cause[0].error.requiredPermission, "orchestration:read");
          out.push([tag, denied]);
        }
      } finally {
        db.prepare("UPDATE auth_sessions SET scopes=?").run(scopes);
      }
      if (process.env.T3GO_FIND_IDLE === "1") {
        await stream({ query: "idle witness" }, 1);
        await stream({ query: "FRESH" }, 2);
        await stream({ query: "FRESH" }, 1);
        const paused = c.stream(
          "orchestration.searchThreadStream",
          { threadId: "a", query: "FRESH" },
          false,
        );
        await until(() => paused.list.length, "unacknowledged final result");
        await delay(61000);
        await stream({ query: "FRESH" }, 1);
        paused.ack();
        await until(() => paused.exit(), "release final result");
        await delay(61000);
        await stream({ query: "FRESH" }, 2);
      }
      db.exec("UPDATE projection_projects SET deleted_at='2020' WHERE project_id='p'");
      await call({ query: "fresh" });
      db.exec("UPDATE projection_projects SET deleted_at=NULL WHERE project_id='p'");
      db.exec(
        "UPDATE orchestration_v2_projection_threads SET deleted_at='2020' WHERE thread_id='bad'",
      );
      await call({ threadId: "bad", query: "broken" });
      db.exec("ALTER TABLE orchestration_v2_projection_turn_items RENAME TO missing_find_items");
      try {
        await call({ threadId: "fork", query: "should encounter missing table", theme: "dark" });
      } finally {
        db.exec("ALTER TABLE missing_find_items RENAME TO orchestration_v2_projection_turn_items");
      }
      return out;
    } finally {
      c.close();
    }
  });
  await withServer(binary, dir, async (_db, _, auth) => {
    const c = await connect(auth);
    try {
      const sub = c.stream("orchestration.searchThreadStream", {
        threadId: "fork",
        query: "fresh",
      });
      await until(() => sub.exit(), "Find on restart");
      assert.equal(sub.list.length, 2);
      results.push(["restart", sub.list, sub.exit()]);
    } finally {
      c.close();
    }
  });
  return results;
}
try {
  const runs = await Promise.allSettled([
    exercise(official, path.join(root, "official")),
    exercise(native, path.join(root, "go")),
  ]);
  for (const result of runs) if (result.status === "rejected") throw result.reason;
  const [ref, go] = runs.map((r) => r.value);
  for (let i = 0; i < ref.length; i++) assert.deepEqual(go[i], ref[i], JSON.stringify(ref[i][0]));
  console.log(
    ref.length +
      " Find requests matched, including stream frames, cache reuse, fork history, schema failures, and navigation",
  );
} finally {
  await rm(root, { recursive: true, force: true });
}
