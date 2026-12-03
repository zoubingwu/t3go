// Compare command-palette searches over the same active, hidden and settled histories.
import assert from "node:assert/strict";
import { mkdir, mkdtemp, rm, writeFile } from "node:fs/promises";
import path from "node:path";
import os from "node:os";
import { withServer, connect, firstFrame } from "./server-fixture.mjs";
import { outsideCall } from "./mcp-transport.mjs";
import { mcpClient } from "./peer-mcp-checks.mjs";
import { thread, runRow } from "./thread-fixture.mjs";

const binaries = process.argv.slice(2);
assert.equal(binaries.length, 2);
const root = await mkdtemp(path.join(os.tmpdir(), "t3-palette-"));
const recent = new Date().toISOString();
const old = "2020-01-01T00:00:00.000Z";
const cutoff = "2024-01-01T00:00:00.000Z";
const method = "orchestration.searchThreads";

function patch(db, id, patch) {
  const row = db
    .prepare("SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id=?")
    .get(id);
  const t = { ...JSON.parse(row.payload_json), ...patch };
  db.prepare(
    "UPDATE orchestration_v2_projection_threads SET title=?,project_id=?,archived_at=?,deleted_at=?,payload_json=? WHERE thread_id=?",
  ).run(t.title, t.projectId, t.archivedAt, t.deletedAt, JSON.stringify(t), id);
}
function seed(db) {
  const insert =
    db.prepare(`INSERT INTO orchestration_v2_projection_messages(message_id,thread_id,role,run_id,streaming,created_at,updated_at,payload_json,search_text)
    VALUES (?,?,?,?,?,?,?,?,?)`);
  function message(id, tid, text, role = "user", opts = {}) {
    const date = opts.createdAt ?? old;
    const m = {
      id,
      threadId: tid,
      runId: null,
      nodeId: null,
      role,
      createdBy: role === "user" ? "user" : "agent",
      creationSource: "web",
      streaming: false,
      text,
      attachments: [],
      createdAt: date,
      updatedAt: date,
      ...opts,
    };
    insert.run(
      id,
      tid,
      role,
      m.runId,
      Number(m.streaming),
      date,
      date,
      JSON.stringify(m),
      opts.searchText ?? null,
    );
  }
  const subjects = [
    ["u1", "Rust compiler"],
    ["u2", "Rust"],
    ["u3", "Compilers"],
    ["u4", "VS Code"],
    ["u5", "JSONSchema"],
    ["u6", "Other"],
    ["u7", "Lakebed"],
    ["u8", "Lakebed UI"],
    ["u9", "Unrelated"],
    ["u10", "file \u4fee\u590d"],
    ["abcde12345", "Clipboard"],
    ["u12", "A quiet terminal"],
    ["u13", "project alpha"],
    ["u14", "Details"],
    ["u15", "Work notes"],
    ["hidden", "Archived"],
    ["side", "Conversation"],
    ["sub", "Worker"],
    ["del", "Deleted"],
    ["detached", "Detached"],
    ["expired", "Wrong project"],
  ];
  for (const [id, title] of subjects) {
    thread(db, id);
    patch(db, id, { title, createdAt: old, settledOverride: "settled", settledAt: old });
  }
  patch(db, "u2", { projectId: "q" });
  patch(db, "u9", { branch: "t3-abcd1234" });
  patch(db, "u8", { branch: "t3/dev-console" });
  const at = Date.parse(recent) - 10000;
  patch(db, "u6", { opens: { score: 2, openedAt: at, picks: [{ query: "rust", at }] } });
  patch(db, "u7", { settledAt: cutoff });
  patch(db, "expired", { projectId: "deleted-project" });
  patch(db, "detached", { settledOverride: null, settledAt: null });
  patch(db, "del", { deletedAt: old });
  patch(db, "hidden", { archivedAt: old });
  patch(db, "side", {
    lineage: {
      rootThreadId: "side",
      parentThreadId: null,
      relationshipToParent: null,
      sideChat: true,
    },
  });
  patch(db, "sub", {
    lineage: { rootThreadId: "u1", parentThreadId: "u1", relationshipToParent: "subagent" },
  });
  patch(db, "u12", {
    pullRequests: [
      {
        host: "github.com",
        repository: "acme/repo",
        number: 321,
        url: "https://github.com/acme/repo/pull/321",
        linkedAt: old,
        source: "manual",
        snapshot: {
          title: "Coastal feature",
          state: "open",
          updatedAt: old,
          syncedAt: old,
          headBranch: "topic",
          baseBranch: "main",
          isDraft: false,
          closedAt: null,
          mergedAt: null,
        },
        stack: null,
      },
    ],
  });
  for (const id of subjects.map(([id]) => id))
    message("m-" + id, id, "rust builds. Keep the widget running", "assistant");
  message("second", "u1", "Rust user message");
  message("old-best", "u1", "rust user older", "user", { createdAt: "2019-01-01T00:00:00.000Z" });
  message("third", "u3", "Trust the draft, but drafts hide fts");
  message("phrase", "u4", "Rust    compiler internals\nÉTÉ déjà vu. Café open");
  message(
    "camel",
    "u5",
    "JSONSchema EASMode parseLakebed123 HTTPServer café \u53ef\u89c1\u4fee\u590d \u4e2d\u6587\u641c\u7d22 한국어 don’t ОШИБКА",
  );
  message("near", "u6", "compiler fixes the rust bug .ts parser.tsx 7cafe52dad 9abcde012");
  message("gaps", "u7", "rust" + " ".repeat(17) + "compiler and rust-compiler");
  message(
    "md",
    "u8",
    "[Search label](https://private-target.test) /api/hooks/task/privatetoken payload",
  );
  message("readable", "u9", "[Assistant quote](t3-citation://v1/x/y/z)", "assistant", {
    searchText: "Visible quotation\nComment: spécial",
  });
  message("async-answer:waiting", "u5", "secret-hidden-message");
  message("notice", "u5", "secret-hidden-message", "user", { createdBy: "agent" });
  message("streaming", "u5", "still in progress", "assistant", { streaming: true });
  message("snip", "u10", "prefix😀 ".repeat(27) + "**needle** in `code` " + "🔧after ".repeat(45));
  message("link", "u14", "alpha +beta [a.b](https://link/foo) _escape [special] !?! stars***");
  message(
    "placeholder",
    "u14",
    "Ultrathink:  [User attached one or more files without additional text. Respond using the conversation context and the attached files.]",
  );
  for (const status of ["rolled_back", "cancelled"]) {
    runRow(db, "u14", status, status === "cancelled" ? 2 : 1, status, null, old);
    message(status + "msg", "u14", "unreachable transcript", "user", { runId: status });
  }
  for (let i = 0; i < 19; i++) {
    const id = "old-" + String(i).padStart(2, "0");
    thread(db, id);
    patch(db, id, {
      title: "Identical " + id,
      createdAt: old,
      settledOverride: "settled",
      settledAt: old,
    });
  }
}
const queries = [
  "rust",
  "ru",
  "fts",
  "compiler",
  "rust compiler",
  '"rust compiler"',
  "“cafe open”",
  "'Rust'",
  "  alpha  ",
  "rust s",
  "compiler rust",
  "rust ui",
  '"cafe"',
  "ÉTÉ",
  "deja",
  "café",
  "été déjà",
  "cafe open",
  "\u4fee\u590d",
  "\u4e2d\u6587",
  "한국",
  "don’t",
  "don't",
  "ОШИБКА",
  "schema",
  "json",
  "server",
  "lakebed",
  "mode",
  ".ts",
  "cafe52",
  "9abcde0",
  "needle",
  "private-target",
  "search label",
  "privatetoken",
  "withheld",
  "visible quotation",
  "spécial",
  "secret-hidden-message",
  "unreachable",
  "user attached",
  "still in progress",
  "widget",
  "a.b",
  "[special]",
  "!?!",
  "***",
  "++",
  "''",
  "🎉",
];
const titles = [
  "rust",
  "rust s",
  "Rust compiler",
  '"rust compiler"',
  "cmpiler",
  "rst",
  "JONS",
  "json schema",
  "vscode",
  "comp",
  "pile",
  "coastal",
  "PR 321",
  "acme/repo#321",
  "https://github.com/acme/repo/pull/321/files",
  "t3-abcd",
  "abcd1234",
  "t3/dev-console",
  "dev console",
  "acme",
  "sandbox",
  "identical",
  "abcde123",
  "file \u4fee\u590d",
  '"old rust"',
];
async function exercise(binary, i) {
  const dir = path.join(root, String(i));
  await mkdir(path.join(dir, "userdata"), { recursive: true });
  await writeFile(
    path.join(dir, "userdata", "settings.json"),
    JSON.stringify({ sidebarAutoSettleAfterDays: null, sidebarAutoSettleOnMerge: false }),
  );
  const observations = [];
  await withServer(binary, dir, async (db, request, c) => {
    for (const [id, title] of [
      ["p", "Acme"],
      ["q", "Other team"],
      ["deleted-project", "Deleted"],
    ]) {
      const folder = path.join(dir, id);
      await mkdir(folder);
      const r = await firstFrame(c, "projects.mutate", {
        type: "project.create",
        commandId: "new-" + id,
        projectId: id,
        title,
        workspaceRoot: folder,
      });
      assert.equal(r._tag, "Success");
    }
    db.prepare(
      "UPDATE projection_projects SET deleted_at=? WHERE project_id='deleted-project'",
    ).run(old);
    seed(db);
    const reader = await mcpClient(c, "read-only");
    const { environmentId } = await (await request("/.well-known/t3/environment")).json();
    async function tool(label, args, fail = false) {
      const result = await outsideCall(c.base, reader, "t3_thread_search", args);
      assert.equal(result?.isError, fail, label + " " + result?.content[0].text);
      const text = result.content[0].text;
      if (!fail) assert.deepEqual(JSON.parse(text), result.structuredContent);
      observations.push(["MCP " + label, text.replaceAll(environmentId, "<environment>")]);
      return result.structuredContent;
    }
    for (const query of new Set([...queries, ...titles])) await tool(query, { query });
    for (const args of [
      {}, { query: 123 }, { query: "x" }, { query: " ".repeat(300) }, { query: "a".repeat(201) },
      { query: "ab", limit: null }, { query: "ab", limit: 51 }, { query: "ab", projectId: " " },
      { titlesOnly: true },
    ]) await tool("bad " + JSON.stringify(args), args, true);
    for (const projectId of ["q", "p", "missing"]) {
      for (const limit of [1, 5, 50]) {
        const { matches } = await tool(projectId + limit, { query: "rust", projectId, limit });
        assert.ok(matches.every(m => m.projectId === projectId));
      }
    }
    const scoped = await tool("own environment", { query: "identical", environmentId });
    assert.equal(scoped.matches.length, 19);
    db.prepare("UPDATE orchestration_v2_projection_messages SET search_text='identical note' WHERE message_id='m-u1'").run();
    const reserved = await tool("reserve one message slot", { query: "identical", limit: 5 });
    assert.deepEqual(reserved.matches.map(m => m.source), ["title", "title", "title", "title", "assistant"]);
    db.prepare("UPDATE orchestration_v2_projection_messages SET search_text=NULL WHERE message_id='m-u1'").run();
    const client = await connect(c);
    async function observe(label, p, expected = "Success") {
      const res = await client.call(method, p);
      assert.equal(res._tag, expected, label + " " + JSON.stringify(res));
      observations.push([label, res]);
      return res.value;
    }
    try {
      async function page(p, tag = "Success") {
        const r = await client.call("orchestration.getOlderSettledThreads", p);
        assert.equal(r._tag, tag, JSON.stringify(r));
        observations.push(["page " + JSON.stringify(p), r]);
        return r.value;
      }
      const first = await page({ before: { settledAt: cutoff }, limit: 5 });
      const last = first.threads.at(-1);
      const second = await page({
        before: { settledAt: last.settledAt, threadId: last.id },
        limit: 5,
      });
      assert.equal(new Set([...first.threads, ...second.threads].map((t) => t.id)).size, 10);
      for (const before of [
        { settledAt: old },
        { settledAt: cutoff },
        { settledAt: old, threadId: " old-07 " },
      ]) {
        for (const projectIds of [undefined, [], ["p"], [" q ", "deleted-project"]]) {
          for (const limit of [0, 2]) await page({ before, projectIds, limit });
        }
      }
      for (const p of [
        {},
        { before: null },
        { before: {} },
        { before: { settledAt: 1 } },
        { before: { settledAt: cutoff, threadId: " " } },
        { before: { settledAt: cutoff } },
        { before: { settledAt: cutoff }, limit: 51 },
        { before: { settledAt: cutoff }, limit: 1, projectIds: [false] },
      ])
        await page(p, "Failure");
      // Force a real cutoff, with ties and exceptions below it.
      const savedRows = new Map();
      for (const { thread_id: id } of db
        .prepare("SELECT thread_id FROM orchestration_v2_projection_threads ORDER BY thread_id")
        .all()) {
        const raw = db
          .prepare("SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id=?")
          .get(id).payload_json;
        savedRows.set(id, raw);
        const i = savedRows.size;
        patch(db, id, { settledAt: i <= 8 ? old : new Date(Date.UTC(2021, 0, i)).toISOString() });
      }
      for (const id of ["old-00", "old-01", "old-02", "abcde12345"])
        patch(db, id, { settledAt: "2015-01-01T00:00:00.000Z" });
      patch(db, "abcde12345", { pinnedAt: old });
      patch(db, "side", {
        lineage: {
          relationshipToParent: "fork",
          parentThreadId: "old-00",
          rootThreadId: "old-00",
          sideChat: true,
        },
      });
      patch(db, "old-01", { snoozedUntil: "2099-01-01T00:00:00.000Z" });
      patch(db, "old-02", { snoozedUntil: old });
      for (const idle of [false, true])
        for (const older of [false, true]) {
          const frame = await firstFrame(c, "orchestration.subscribeShell", {
            omitIdleSubagents: idle,
            omitOlderSettled: older,
          });
          assert.equal(frame.kind, "snapshot", JSON.stringify(frame).slice(0, 200));
          const http = await (
            await request(
              "/api/orchestration/shell?omitIdleSubagents=" +
                Number(idle) +
                "&omitOlderSettled=" +
                Number(older),
            )
          ).json();
          const fields = (s) => ({
            threads: s.threads,
            olderSettled: s.olderSettled,
            snapshotSequence: s.snapshotSequence,
          });
          assert.deepEqual(fields(frame.snapshot), fields(http));
          observations.push(["shell " + idle + older, fields(http)]);
          if (older) {
            assert(http.olderSettled.counts.reduce((n, c) => n + c.count, 0) > 0);
            const ids = new Set(http.threads.map((t) => t.id));
            for (const id of ["old-00", "old-01", "abcde12345"]) assert(ids.has(id), id);
            assert(!ids.has("old-02"), "expired snooze below the cutoff");
          }
        }
      for (const [id, raw] of savedRows)
        db.prepare(
          "UPDATE orchestration_v2_projection_threads SET payload_json=? WHERE thread_id=?",
        ).run(raw, id);
      for (const q of queries) await observe("indexed " + q, { query: q });
      for (const query of titles)
        await observe("title " + query, {
          query,
          titlesOnly: true,
          olderSettledBefore: cutoff,
          environmentLabel: "Sandbox",
        });
      for (const p of [
        { titlesOnly: true },
        { olderSettledBefore: cutoff },
        { olderSettledBefore: cutoff, projectIds: [] },
        { olderSettledBefore: cutoff, projectIds: [" q "] },
        { projectIds: ["q"] },
        { limit: 2 },
      ])
        await observe(JSON.stringify(p), { query: "rust", ...p });
      // Corrupt just one old project row so the decoder's row index is observable.
      const stored = db
        .prepare(
          "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id='u2'",
        )
        .get().payload_json;
      for (const fields of [
        { title: 7 },
        { createdAt: null },
        { opens: 9 },
        { branch: 2 },
        { pullRequests: {} },
        { pullRequests: [{ host: "example.com" }] },
        { pullRequests: 1 },
        { linkedPullRequest: 3 },
        { linkedPullRequest: {} },
      ]) {
        patch(db, "u2", fields);
        try {
          await observe(
            "invalid old row " + JSON.stringify(fields),
            { query: "anything", titlesOnly: true, olderSettledBefore: cutoff, projectIds: ["q"] },
            "Failure",
          );
        } finally {
          db.prepare(
            "UPDATE orchestration_v2_projection_threads SET title=?,payload_json=? WHERE thread_id='u2'",
          ).run(JSON.parse(stored).title, stored);
        }
      }
      db.prepare(
        "INSERT INTO orchestration_v2_projection_messages(message_id,thread_id,role,streaming,created_at,updated_at,payload_json) VALUES('','u4','user',0,?,?,?)",
      ).run(old, old, '{"text":"malformed record"}');
      try {
        await observe("invalid stored message id", { query: "malformed record" }, "Failure");
      } finally {
        db.exec("DELETE FROM orchestration_v2_projection_messages WHERE message_id=''");
      }
      const read = await observe("readable", { query: "visible quotation" });
      assert.equal(read.matches[0].messageId, "readable");
      const safe = await observe("hook secret", { query: "privatetoken" });
      assert.deepEqual(safe.matches, []);
      const neighboring = await observe("hook redacted before snippet", { query: "search label" });
      assert(neighboring.matches.some((hit) => hit.snippet.includes("[withheld]")));
      assert(!JSON.stringify(neighboring.matches).includes("privatetoken"));
      const picked = await observe("pick", { query: "rust", limit: 1 });
      assert.equal(picked.matches[0].threadId, "u6");
      assert.equal(
        (
          await observe("title limit", {
            query: "identical",
            olderSettledBefore: cutoff,
            titlesOnly: true,
          })
        ).threads.length,
        15,
      );
      for (const p of [
        {},
        { query: null },
        { query: " x" },
        { query: "a".repeat(201) },
        { query: "😀".repeat(101) },
        ...[0, 51, 1.9, null, "NaN"].map((limit) => ({ query: "okay", limit })),
        { query: "ok", titlesOnly: 1 },
        { query: "ok", olderSettledBefore: 3 },
        { query: "ok", environmentLabel: null },
        { query: "ok", projectIds: null },
        { query: "ok", projectIds: ["q", " "] },
        { query: "ok", projectIds: [9] },
      ])
        await observe("bad " + JSON.stringify(p), p, "Failure");
      const saved = db.prepare("SELECT scopes FROM auth_sessions LIMIT 1").get().scopes;
      db.prepare("UPDATE auth_sessions SET scopes='[]'").run();
      for (const p of [{ query: "rust" }, { query: "x" }]) {
        const r = await firstFrame(c, method, p);
        assert.equal(r._tag, "Failure");
        observations.push(["scope " + p.query, r]);
      }
      for (const payload of [
        { before: { settledAt: cutoff }, limit: 1 },
        { before: {}, limit: 1 },
      ]) {
        const r = await firstFrame(c, "orchestration.getOlderSettledThreads", payload);
        assert.equal(r._tag, "Failure");
        observations.push(["page permission", r]);
      }
      db.prepare("UPDATE auth_sessions SET scopes=?").run(saved);
      db.exec("BEGIN IMMEDIATE");
      try {
        db.exec(
          "UPDATE orchestration_v2_projection_messages SET payload_json=json_set(payload_json,'$.text','uncommitted') WHERE message_id='readable'",
        );
        const ret = await Promise.all(
          Array.from({ length: 6 }, () => client.call(method, { query: "visible quotation" })),
        );
        assert(ret.every((x) => x.value?.matches[0]?.messageId === "readable"));
        observations.push(["writer", ret]);
      } finally {
        db.exec("ROLLBACK");
      }
      db.exec(
        "UPDATE orchestration_v2_projection_messages SET streaming=0,payload_json=json_set(payload_json,'$.streaming',json('false')) WHERE message_id='streaming'",
      );
      assert.equal(
        (await observe("finished", { query: "still in progress" })).matches[0].messageId,
        "streaming",
      );
      const fill = (prefix, n, text, tid = "u14") =>
        db
          .prepare(`WITH RECURSIVE nums(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM nums WHERE i<?)
     INSERT INTO orchestration_v2_projection_messages(message_id,thread_id,role,streaming,created_at,updated_at,payload_json)
     SELECT ?||i,?,'assistant',0,?,?,json_object('text',?) FROM nums`)
          .run(n, prefix, tid, old, old, text);
      fill("early-", 1, "kestrel ci", "u3");
      fill("noise-", 9999, "kestrel packages");
      assert.equal(
        (await observe("9999 newer", { query: "kestrel ci" })).matches[0].messageId,
        "early-1",
      );
      fill("last-", 1, "kestrel packages");
      assert.deepEqual((await observe("10000 newer", { query: "kestrel ci" })).matches, []);
      assert.equal((await observe("2000 returned", { query: "kestrel" })).matches[0].hits, 2000);
      assert.equal(
        (await observe("exact phrase candidates", { query: '"kestrel packages"' })).matches[0].hits,
        10000,
      );
      db.exec(
        "DELETE FROM orchestration_v2_projection_messages WHERE message_id LIKE 'noise-%' OR message_id='last-1'",
      );
      for (const name of ["insert", "update", "delete"])
        db.exec("DROP TRIGGER orchestration_v2_message_search_" + name);
      db.exec("DROP TABLE orchestration_v2_message_search");
      for (const query of queries) {
        await observe("scan " + query, { query });
        await tool("scan " + query, { query });
      }
      fill("scan-noise-", 19999, "unrelated payload");
      assert.equal(
        (await observe("19999 newer", { query: "kestrel ci" })).matches[0].messageId,
        "early-1",
      );
      fill("last-", 1, "unrelated payload");
      assert.deepEqual((await observe("20000 newer", { query: "kestrel ci" })).matches, []);
      db.exec(
        "DELETE FROM orchestration_v2_projection_messages WHERE message_id LIKE 'scan-noise-%' OR message_id='last-1'",
      );
      db.exec("ALTER TABLE orchestration_v2_projection_messages RENAME TO missing_messages");
      try {
        await observe("SQL error", { query: "rust" }, "Failure");
        await tool("SQL error", { query: "rust" }, true);
      } finally {
        db.exec("ALTER TABLE missing_messages RENAME TO orchestration_v2_projection_messages");
      }
    } finally {
      client.close();
    }
  });
  await withServer(binary, dir, async (db, _, c) => {
    const r = await firstFrame(c, method, { query: "rust", limit: 3, olderSettledBefore: cutoff });
    assert.equal(r._tag, "Success");
    observations.push(["restart", r]);
  });
  return observations;
}
try {
  const [a, b] = await Promise.allSettled(binaries.map(exercise));
  for (const r of [a, b]) if (r.status === "rejected") throw r.reason;
  for (let i = 0; i < a.value.length; i++) assert.deepEqual(b.value[i], a.value[i], a.value[i][0]);
  console.log(a.value.length + " matching palette search responses");
} finally {
  await rm(root, { recursive: true, force: true });
}
