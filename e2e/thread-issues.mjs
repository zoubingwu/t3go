// Link tracker issues through RPC and read their threads back across projects.
import assert from "node:assert/strict";
import { mkdtemp, rm } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { connect, firstFrame, until, withServer } from "./server-fixture.mjs";
import { at, thread } from "./thread-fixture.mjs";
import { set } from "./queue-fixture.mjs";

const [official, ported] = process.argv.slice(2);
const rpc = "orchestration.dispatchCommand",
  query = "issues.linkedThreads";
const key = {
  tracker: "linear",
  host: "  İSSUES.Example ",
  scope: "Org/TEAM ",
  key: " OPS-42 ",
};
const canonical = {
  tracker: "linear",
  host: "i\u0307ssues.example",
  scope: "org/team",
  key: "OPS-42",
};
const link = (threadId, commandId, extra = {}) => ({
  type: "thread.issue.link",
  threadId,
  commandId,
  ...key,
  projectId: "p",
  url: "https://issues.example/ops-42",
  title: " Fix project selection ",
  displayKey: "OPS-42",
  source: "manual",
  ...extra,
});
const unlink = (threadId, commandId, extra = {}) => ({
  type: "thread.issue.unlink",
  threadId,
  commandId,
  ...key,
  ...extra,
});
function normalized(value) {
  return JSON.parse(
    JSON.stringify(value, (_, v) => {
      if (typeof v === "string" && v !== at && /^\d{4}-\d\d-\d\dT/.test(v))
        return "clock";
      if (typeof v === "string" && v.startsWith("event:thread:"))
        return v.replace(/:[a-f0-9-]{36}$/, ":uuid");
      return v;
    }),
  );
}

async function observe(binary) {
  const dir = await mkdtemp(path.join(os.tmpdir(), "t3go-issues-"));
  const seen = {};
  try {
    await withServer(binary, dir, async (db, http, auth) => {
      const c = await connect(auth),
        viewer = await connect(auth);
      const send = async (command) =>
        (seen[command.commandId] = await c.call(rpc, command));
      const read = async (label, k) => (seen[label] = await c.call(query, k));
      const issues = (id) =>
        JSON.parse(
          db
            .prepare(
              "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id=?",
            )
            .get(id).payload_json,
        ).issues;
      try {
        await c.call("projects.mutate", {
          type: "project.create",
          commandId: "p",
          projectId: "p",
          title: "Issues",
          workspaceRoot: dir,
        });
        for (const id of [
          "normal",
          "archive",
          "deleted",
          "other",
          "side",
          "fault",
          "concurrent",
        ])
          thread(db, id, null, id === "side");
        set(db, "threads", "thread_id", "archive", {
          archivedAt: at,
          settledOverride: "settled",
        });
        set(db, "threads", "thread_id", "deleted", { deletedAt: at });
        set(db, "threads", "thread_id", "other", { settledAt: at });
        db.prepare(
          "UPDATE orchestration_v2_projection_threads SET archived_at=? WHERE thread_id='archive'",
        ).run(at);
        db.prepare(
          "UPDATE orchestration_v2_projection_threads SET deleted_at=? WHERE thread_id='deleted'",
        ).run(at);
        await read("empty", key);
        const stream = viewer.stream("orchestration.subscribeThread", {
          threadId: "normal",
          requestCompletionMarker: true,
        });
        await until(
          () => stream.list.some((x) => x.kind === "synchronized"),
          "initial projection",
        );
        await send(link("normal", "first"));
        seen.firstLink = issues("normal");
        assert.equal(seen.firstLink.length, 1);
        assert.equal(seen.firstLink[0].host, canonical.host);
        assert.equal(seen.firstLink[0].scope, "Org/TEAM");
        await send(
          link("normal", "duplicate", {
            ...canonical,
            title: "replacement",
            source: "agent",
            projectId: "another",
          }),
        );
        assert.deepEqual(issues("normal"), seen.firstLink);
        await send(
          link("normal", "distinct-case", { ...canonical, key: "ops-42" }),
        );
        await send(
          link("normal", "distinct-tracker", {
            tracker: "github",
            source: "agent",
          }),
        );
        await read("different-key", { ...key, key: "ops-42" });
        await read("different-tracker", { ...key, tracker: "github" });
        await send(unlink("normal", "absent", { key: "99" }));
        await send(link("archive", "archived"));
        await send(link("deleted", "deleted"));
        await send(link("side", "side"));
        await send(link("other", "other", { projectId: "another" }));
        db.prepare(
          "UPDATE orchestration_v2_projection_threads SET updated_at=? WHERE thread_id IN ('normal','other')",
        ).run(at);
        await read("matched", canonical);
        assert.deepEqual(
          seen.matched.value.threads.map((t) => t.id),
          ["normal", "other", "archive"],
        );
        await send(unlink("normal", "remove", canonical));
        await read("removed", key);
        await until(
          () =>
            stream.list.filter((x) => x.event?.type === "thread.issue-synced")
              .length === 6,
          "live issue changes",
        );
        seen.live = stream.list.filter((x) => x.kind === "event");
        stream.stop();
        const replay = viewer.stream("orchestration.subscribeThread", {
          threadId: "normal",
          afterSequence: 0,
          requestCompletionMarker: true,
        });
        await until(
          () => replay.list.some((x) => x.kind === "synchronized"),
          "backlog",
        );
        seen.replay = replay.list;
        replay.stop();
        for (const [k, v] of [
          ["tracker", " tracker/name "],
          ["tracker", "x".repeat(65)],
          ["scope", " "],
          ["key", null],
        ]) {
          await read("invalid " + k + v, { ...key, [k]: v });
        }
        await send(link("normal", "invalid-source", { source: "unknown" }));
        const concurrent = link("concurrent", "together");
        seen.concurrent = await Promise.all([
          viewer.call(rpc, concurrent),
          c.call(rpc, concurrent),
        ]);
        assert.deepEqual(...seen.concurrent);
        assert.equal(issues("concurrent").length, 1);
        db.exec(
          "CREATE TRIGGER fail_issue BEFORE UPDATE ON orchestration_v2_projection_threads WHEN OLD.thread_id='fault' BEGIN SELECT RAISE(ABORT,'issue write failed'); END",
        );
        await send(link("fault", "fault"));
        assert.equal(seen.fault._tag, "Failure");
        assert.equal(issues("fault"), undefined);
        db.exec("DROP TRIGGER fail_issue");
        seen.retry = await c.call(rpc, link("fault", "fault"));
        assert.equal(seen.retry._tag, "Success");
        const scopes = db
          .prepare(
            "SELECT scopes FROM auth_sessions WHERE revoked_at IS NULL LIMIT 1",
          )
          .get().scopes;
        try {
          db.prepare("UPDATE auth_sessions SET scopes=?").run(
            '["orchestration:read"]',
          );
          seen.readOnly = await firstFrame(auth, query, key);
          seen.denyWrite = await firstFrame(
            auth,
            rpc,
            unlink("fault", "unauthorized"),
          );
          db.prepare("UPDATE auth_sessions SET scopes=?").run("[]");
          seen.denyRead = await firstFrame(auth, query, key);
        } finally {
          db.prepare("UPDATE auth_sessions SET scopes=?").run(scopes);
        }
        const row = db
          .prepare(
            "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id='other'",
          )
          .get();
        db.exec(
          "UPDATE orchestration_v2_projection_threads SET payload_json=json_set(payload_json,'$.issues[0].host',NULL) WHERE thread_id='other'",
        );
        seen.badStoredLink = await c.call(query, key);
        db.exec(
          "UPDATE orchestration_v2_projection_threads SET payload_json=json_set(payload_json,'$.issues[0].host',12) WHERE thread_id='other'",
        );
        seen.numericHost = await c.call(query, key);
        db.exec(
          "UPDATE orchestration_v2_projection_threads SET payload_json=json_set(payload_json,'$.issues[0]','bad linked row') WHERE thread_id='other'",
        );
        seen.badJSON = await c.call(query, key);
        db.prepare(
          "UPDATE orchestration_v2_projection_threads SET payload_json=? WHERE thread_id='other'",
        ).run(row.payload_json);
        seen.events = db
          .prepare(
            "SELECT stream_id,command_id,event_type,metadata_json,payload_json FROM orchestration_events WHERE event_type='thread.issue-synced' ORDER BY sequence",
          )
          .all()
          .map((r) => ({
            ...r,
            metadata_json: JSON.parse(r.metadata_json),
            payload_json: JSON.parse(r.payload_json),
          }));
        seen.receipts = db
          .prepare(
            "SELECT command_id,command_type,status,result_sequence,error FROM orchestration_command_receipts WHERE command_type IN ('thread.issue.link','thread.issue.unlink') ORDER BY rowid",
          )
          .all();
      } finally {
        viewer.close();
        c.close();
      }
    });
    await withServer(binary, dir, async (db, http, auth) => {
      seen.restarted = await firstFrame(auth, query, canonical);
      seen.replayed = await firstFrame(auth, rpc, link("normal", "first"));
      assert.deepEqual(seen.replayed, seen.first);
    });
    return normalized(seen);
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}
const expected = await observe(official),
  actual = await observe(ported);
for (const k of Object.keys(expected))
  assert.deepEqual(actual[k], expected[k], k);
console.log(Object.keys(expected).length + " matching issue link observations");
