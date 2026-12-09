// Read the same timeline through both released HTTP contracts, including opaque cursors.
import assert from "node:assert/strict";
import { mkdtemp, rm } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { firstFrame, withServer } from "./server-fixture.mjs";
import { at, thread, runRow, item } from "./thread-fixture.mjs";

function seed(db) {
  db.exec("BEGIN");
  for (const id of ["empty", "older", "turns", "work", "bytes"]) thread(db, id);
  for (const [id, n] of [
    ["older", 238],
    ["turns", 118],
    ["work", 179],
    ["bytes", 9],
  ]) {
    let run = null;
    for (let i = 0; i < n; i++) {
      const key = id + "-" + i;
      if ((id === "turns" && i % 3 === 0) || (id === "work" && i === 0)) {
        run = "run-" + key;
        runRow(db, id, run, i + 1, "completed", at, at);
        item(
          db,
          id,
          key,
          i + 1,
          "user_message",
          {
            createdBy: "user",
            creationSource: "web",
            inputIntent: "turn_start",
            messageId: "m-" + key,
            text: key,
            attachments: [],
          },
          run,
        );
      } else if (id === "work" || (id === "older" && i % 4 === 0)) {
        item(
          db,
          id,
          key,
          i + 1,
          "command_execution",
          { input: "echo", output: i % 2 === 0 ? "abc" : "file not found" },
          run,
        );
      } else {
        item(
          db,
          id,
          key,
          i + 1,
          "assistant_message",
          {
            messageId: "m-" + key,
            text: id === "bytes" ? "\u5de5\u5177<>&".repeat(21000) : key,
            streaming: false,
          },
          run,
        );
      }
    }
  }
  for (let n = 0; n < 118; n += 3) {
    const key = "turns-" + n,
      runId = "run-" + key,
      id = "m-" + key;
    const payload = {
      id,
      threadId: "turns",
      runId,
      nodeId: null,
      role: "user",
      createdBy: "user",
      creationSource: "web",
      text: key,
      attachments: [],
      streaming: false,
      createdAt: at,
      updatedAt: at,
    };
    db.prepare(
      "INSERT INTO orchestration_v2_projection_messages(message_id,thread_id,run_id,role,streaming,created_at,updated_at,payload_json) VALUES(?,'turns',?,'user',0,?,?,?)",
    ).run(id, runId, at, at, JSON.stringify(payload));
  }
  thread(db, "mixed");
  const mixRun = "mix-run";
  runRow(db, "mixed", mixRun, 1, "completed", at, at);
  item(
    db,
    "mixed",
    "mix-user",
    1,
    "user_message",
    {
      createdBy: "user",
      creationSource: "web",
      inputIntent: "turn_start",
      messageId: "mix-u",
      text: "prompt",
      attachments: [],
    },
    mixRun,
  );
  for (let i = 2; i < 184; i++) {
    if ([20, 180, 183].includes(i))
      item(
        db,
        "mixed",
        "mix-" + i,
        i,
        "assistant_message",
        {
          phase: i === 183 ? "final_answer" : "commentary",
          messageId: "mix-m-" + i,
          text: "message " + i,
          streaming: false,
        },
        mixRun,
      );
    else
      item(
        db,
        "mixed",
        "mix-" + i,
        i,
        "command_execution",
        { input: "echo", output: "ok" },
        mixRun,
      );
  }
  const offWindow = {
    id: "off-window-user",
    threadId: "turns",
    runId: null,
    nodeId: null,
    role: "user",
    createdBy: "user",
    creationSource: "web",
    text: "Latest edit",
    attachments: [],
    streaming: false,
    createdAt: at,
    updatedAt: "2030-04-01T00:00:00.000Z",
  };
  db.prepare(
    "INSERT INTO orchestration_v2_projection_messages(message_id,thread_id,role,streaming,created_at,updated_at,payload_json) VALUES(?,?,'user',0,?,?,?)",
  ).run(
    offWindow.id,
    "turns",
    at,
    offWindow.updatedAt,
    JSON.stringify(offWindow),
  );
  thread(db, "oversized");
  for (let n = 0; n < 3; n++)
    item(db, "oversized", "big-" + n, n, "assistant_message", {
      messageId: "huge-" + n,
      text: n === 1 ? "\u4e16".repeat(360000) : "ok",
      streaming: false,
    });
  thread(db, "body-previews");
  item(db, "body-previews", "thought", 1, "reasoning", {
    text: "**Inspecting**\n" + "some thought ".repeat(65),
    streaming: false,
  });
  thread(db, "tools");
  for (const [i, output] of [
    {
      structuredContent: {
        sentMessage: "done",
        created: true,
        threads: [{ threadId: "other" }],
      },
    },
    [{ text: { text: JSON.stringify({ _tag: "OrchestratorMcpFailure" }) } }],
    {
      htmlRender: {
        attachmentId: "attachment",
        height: 22,
        title: "   ",
        heights: [
          [728, 220],
          [320, 300],
        ],
      },
    },
    {
      t3McpApp: {
        server: "app",
        tool: "preview",
        resourceUri: "ui://view",
        attachmentId: "page",
        csp: { connectDomains: ["https://example.com"] },
        permissions: { microphone: {} },
      },
    },
    { nested: { tool: "unknown" } },
  ].entries())
    item(db, "tools", "tool-" + i, i + 1, "dynamic_tool", {
      toolName: "render",
      input: " \u8bf7\u6c42".repeat(10000),
      output,
    });
  item(db, "tools", "file", 6, "file_change", {
    fileName: "readme.txt",
    diffStr: "raw",
    oldStr: "a",
    newStr: "b",
  });
  thread(db, "fork", { type: "run", threadId: "turns", runId: "run-turns-90" });
  item(db, "fork", "child", 1, "assistant_message", {
    messageId: "child-msg",
    text: "child",
    streaming: false,
  });
  db.exec("COMMIT");
}

const cursor = (id, key, pos, inclusive = false) =>
  Buffer.from(
    JSON.stringify({
      v: 1,
      seq: 0,
      st: id,
      si: key,
      p: pos,
      ...(inclusive && { inclusive }),
    }),
  ).toString("base64url");
const [official, ported] = process.argv.slice(2).map((s) => path.resolve(s));
const dirs = await Promise.all(
  [official, ported].map(() => mkdtemp(path.join(os.tmpdir(), "t3go-page-"))),
);
try {
  await withServer(official, dirs[0], (a, A, connA) =>
    withServer(ported, dirs[1], async (b, B, connB) => {
      seed(a);
      seed(b);
      const same = async (route, status = 200) => {
        const read = async (open) => {
          const r = await open("/api/orchestration/threads/" + route);
          const text = await r.text();
          const json = text && JSON.parse(text);
          if (json?.traceId) delete json.traceId;
          return [r.status, json];
        };
        const [x, y] = await Promise.all([read(A), read(B)]);
        assert.equal(
          x[0],
          status,
          route + " release: " + JSON.stringify(x[1])?.slice(0, 180),
        );
        assert.equal(
          y[0],
          status,
          route + " Go: " + JSON.stringify(y[1])?.slice(0, 180),
        );
        // Compare complete bodies, reporting the exact differing field without dumping large transcripts.
        const compare = (p, q, at) => {
          if (p === q) return;
          if (p && q && typeof p === "object" && typeof q === "object") {
            assert.deepEqual(
              Object.keys(p).sort(),
              Object.keys(q).sort(),
              route + " " + at,
            );
            for (const k of Object.keys(p)) compare(p[k], q[k], at + "." + k);
          } else assert.deepEqual(q, p, route + " " + at);
        };
        compare(x[1], y[1], "body");
        return x[1];
      };
      const preview = await same("body-previews/bounded?compactItemBodies=1");
      const thought = preview.projection.visibleTurnItems[0].item;
      assert.ok(thought.text.startsWith("**Inspecting**\n"));
      assert.equal(thought.textOmitted, true);
      assert.ok(thought.text.length <= 200);
      await same(
        "body-previews/history?cursor=" +
          cursor("body-previews", "end", 10) +
          "&compactItemBodies=1",
      );
      for (const id of [
        "empty",
        "older",
        "turns",
        "work",
        "bytes",
        "oversized",
      ]) {
        const initial = await same(id + "/bounded");
        const seen = initial.projection.visibleTurnItems.map(
          (r) => r.sourceItemId,
        );
        let next = initial.historyCursor;
        while (next) {
          const page = await same(id + "/history?cursor=" + next);
          assert.ok(page.items.length);
          seen.unshift(...page.items.map((r) => r.sourceItemId));
          next = page.nextCursor;
        }
        assert.equal(new Set(seen).size, seen.length);
        assert.equal(
          seen.length,
          {
            empty: 0,
            older: 238,
            turns: 118,
            work: 179,
            bytes: 9,
            oversized: 3,
          }[id],
        );
        await same(
          id + "/bounded?compactIds=1&compactTurnItems=1&dedupeBodies=1",
        );
      }
      const pruned = await same("turns/bounded?pruneOffWindowMessages=1");
      assert.ok(
        pruned.projection.messages.some((m) => m.id === "off-window-user"),
      );
      const deduped = await same("turns/bounded?dedupeBodies=1");
      assert.ok(
        deduped.projection.visibleTurnItems.some(
          (r) => r.item.textOmitted === true,
        ),
      );
      for (const id of ["older", "turns", "work", "bytes"]) {
        const c = cursor(id, "stale", 10000);
        for (const opts of [
          "",
          "&compactIds=1",
          "&view=conversation",
          "&throughEntryId=m-" + id + "-1",
          "&deferWork=1",
        ]) {
          await same(id + "/history?cursor=" + c + opts);
        }
      }
      await same("tools");
      await same(
        "tools/history?compactIds=1&cursor=" + cursor("tools", "missing", 200),
      );
      for (const id of ["work", "turns"]) {
        for (const [method, extra] of [
          [
            "orchestration.subscribeThread",
            {
              acceptBoundedSnapshot: true,
              acceptDeferredTurns: true,
              acceptDeferredWork: true,
              acceptPrunedOffWindowMessages: true,
              acceptCompactIds: true,
              acceptDedupedBodies: true,
              acceptCompactTurnItems: true,
            },
          ],
          ["orchestration.subscribeThread", {}],
          ["orchestration.getThreadProjection", {}],
        ]) {
          const frames = await Promise.all(
            [connA, connB].map((c) =>
              firstFrame(c, method, { threadId: id, ...extra }),
            ),
          );
          assert.deepEqual(frames[1], frames[0], method);
        }
      }
      for (const c of [
        cursor("older", "unknown", 102),
        cursor("older", "unknown", 138, true),
        cursor("older", "older-43", 0, true),
      ]) {
        await same("older/history?cursor=" + c);
      }
      await Promise.all(
        Array.from({ length: 8 }, () =>
          same("turns/history?cursor=" + cursor("turns", "turns-31", 0)),
        ),
      );
      for (const [threadId, itemId] of [
        ["work", "work-1"],
        ["tools", "tool-0"],
        ["tools", "tool-3"],
        ["tools", "file"],
        ["tools", "unknown"],
        ["absent", "work-1"],
      ]) {
        const frames = await Promise.all(
          [connA, connB].map((c) =>
            firstFrame(c, "orchestration.getTurnItem", {
              threadId,
              itemId,
              revision: "previous",
            }),
          ),
        );
        assert.equal(frames[0]._tag, "Success");
        assert.deepEqual(frames[1], frames[0], itemId);
      }
      for (const payload of [
        {},
        { threadId: 17, itemId: "x" },
        { threadId: "tools", itemId: " " },
        { threadId: "tools", itemId: "file", revision: null },
        { threadId: "tools", itemId: "file", revision: 1 },
      ]) {
        const frames = await Promise.all(
          [connA, connB].map((c) =>
            firstFrame(c, "orchestration.getTurnItem", payload),
          ),
        );
        assert.deepEqual(frames[1], frames[0], JSON.stringify(payload));
      }
      await same("fork/history?cursor=" + cursor("fork", "child", 0));
      await same("fork/bounded");
      const mixed = await same("mixed/bounded?deferWork=1&deferTurns=1");
      const mixedAnchor = mixed.projection.visibleTurnItems.find(
        (r) => r.item.deferredWork,
      );
      assert.equal(mixedAnchor.item.deferredWork.deferredTurn, true);
      assert.ok(
        mixed.projection.visibleTurnItems.some(
          (r) => r.sourceItemId === "mix-183",
        ),
      );
      const workQuery =
        "mixed/history?view=work&throughEntryId=" +
        mixedAnchor.sourceItemId +
        "&cursor=";
      const firstMixed = await same(
        workQuery + mixedAnchor.item.deferredWork.cursor,
      );
      assert.ok(firstMixed.items.some((r) => r.sourceItemId === "mix-180"));
      if (firstMixed.nextCursor) await same(workQuery + firstMixed.nextCursor);
      const folded = await same("work/bounded?deferWork=1");
      const anchor = folded.projection.visibleTurnItems.find(
        (r) => r.item.deferredWork,
      );
      assert.ok(anchor);
      await same(
        "work/history?view=work&cursor=" +
          anchor.item.deferredWork.cursor +
          "&throughEntryId=" +
          anchor.sourceItemId,
      );
      await same(
        "work/history?view=work&cursor=" +
          anchor.item.deferredWork.cursor +
          "&throughEntryId=missing",
        500,
      );
      for (const suffix of [
        "",
        "?cursor=",
        "?cursor=%20",
        "?cursor=x&view=bogus",
        "?cursor=x&throughEntryId=%20",
        "?cursor=x",
      ])
        await same("older/history" + suffix, 400);
      await same(
        "absent/history?cursor=" + cursor("absent", "missing", 0),
        404,
      );
      const creds = [a, b].map(
        (db) => db.prepare("SELECT scopes FROM auth_sessions").get().scopes,
      );
      for (const db of [a, b])
        db.prepare("UPDATE auth_sessions SET scopes=?").run(
          '["terminal:read"]',
        );
      await same("older/history?cursor=x", 403);
      await same("older/history", 400);
      await same("older/bounded", 403);
      for (const [i, db] of [a, b].entries())
        db.prepare("UPDATE auth_sessions SET scopes=?").run(creds[i]);
      for (const db of [a, b])
        db.prepare(
          "UPDATE orchestration_v2_projection_turn_items SET payload_json='{}' WHERE turn_item_id='older-0'",
        ).run();
      await same("older/bounded");
      await same("older/history?cursor=" + cursor("older", "older-180", 180));
      await same(
        "older/history?cursor=" + cursor("older", "older-100", 100),
        500,
      );
      await same("older/history?cursor=" + cursor("older", "older-1", 1), 500);
      const invalidItems = await Promise.all(
        [connA, connB].map((c) =>
          firstFrame(c, "orchestration.getTurnItem", {
            threadId: "older",
            itemId: "older-0",
          }),
        ),
      );
      assert.deepEqual(invalidItems[1], invalidItems[0]);
    }),
  );
  const reopen = async (binary, dir) =>
    withServer(binary, dir, async (_, open) => {
      const response = await open(
        "/api/orchestration/threads/turns/history?cursor=" +
          cursor("turns", "turns-49", 0),
      );
      assert.equal(response.status, 200);
      return response.json();
    });
  const reopened = await Promise.all(
    [official, ported].map((bin, i) => reopen(bin, dirs[i])),
  );
  assert.deepEqual(reopened[1], reopened[0]);
  console.log(
    "Official and Go bounded snapshots, history pages and cursor/error contracts match.",
  );
} finally {
  await Promise.all(dirs.map((d) => rm(d, { recursive: true, force: true })));
}
