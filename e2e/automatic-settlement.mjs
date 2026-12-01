// Exercise spontaneous settlement through settings, the periodic clock and process restart.
import assert from "node:assert/strict";
import { mkdtemp, mkdir, rm, writeFile, readFile } from "node:fs/promises";
import { existsSync } from "node:fs";
import { setTimeout as delay } from "node:timers/promises";
import os from "node:os";
import path from "node:path";
import { connect, firstFrame, until, withServer } from "./server-fixture.mjs";
import { thread, runRow, item } from "./thread-fixture.mjs";

const bins = process.argv.slice(2, 4);
assert.equal(bins.length, 2);
const root = await mkdtemp(path.join(os.tmpdir(), "t3-auto-settlement-"));
const day = 86_400_000;
const date = (offset) => new Date(Date.now() + offset).toISOString();
const tenDays = date(-10 * day),
  twoDays = date(-2 * day);
const old = date(-20 * day),
  prior = date(-12 * day),
  recent = date(-day / 2),
  future = date(15 * day);
const disabled = {
  sidebarAutoSettleAfterDays: null,
  sidebarAutoSettleOnMerge: false,
  sidebarAutoSettleKeepPullRequests: true,
};
function pr(state, source = "manual", linkedAt = old, at = prior) {
  return {
    host: "github.com",
    repository: "example/project",
    number: 1,
    url: "https://github.com/example/project/pull/1",
    source,
    linkedAt,
    stack: null,
    snapshot:
      state === null
        ? null
        : {
            state,
            title: "fixture",
            headBranch: "topic",
            baseBranch: "main",
            isDraft: false,
            updatedAt: at,
            syncedAt: at,
            closedAt: state === "closed" ? at : null,
            mergedAt: state === "merged" ? at : null,
          },
  };
}
async function exercise(binary, i) {
  const dir = path.join(root, String(i)),
    userdata = path.join(dir, "userdata");
  await mkdir(userdata, { recursive: true });
  await writeFile(
    path.join(userdata, "settings.json"),
    JSON.stringify(disabled),
  );
  const binDir = path.join(dir, "bin");
  await mkdir(binDir);
  await writeFile(
    path.join(binDir, "codex"),
    "#!" +
      process.execPath +
      "\n" +
      (await readFile(
        new URL("./fixtures/codex-attachments.mjs", import.meta.url),
        "utf8",
      )),
    { mode: 0o755 },
  );
  const env = {
    SHELL: "/bin/sh",
    T3CODE_TERMINAL_SHELL: "/bin/sh",
    T3GO_FIXTURE_LOG: path.join(dir, "codex.ndjson"),
    PATH: binDir + path.delimiter + process.env.PATH,
  };
  const obs = [];
  const state = (db, id) =>
    JSON.parse(
      db
        .prepare(
          "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id=?",
        )
        .get(id).payload_json,
    );
  const patch = (db, id, fields) => {
    const t = { ...state(db, id), ...fields };
    db.prepare(
      "UPDATE orchestration_v2_projection_threads SET project_id=?,created_at=?,updated_at=?,archived_at=?,deleted_at=?,payload_json=? WHERE thread_id=?",
    ).run(
      t.projectId,
      t.createdAt,
      t.updatedAt,
      t.archivedAt,
      t.deletedAt,
      JSON.stringify(t),
      id,
    );
  };
  const seed = (db, id, fields = {}) => {
    thread(db, id);
    patch(db, id, { createdAt: old, updatedAt: old, ...fields });
  };
  const settled = (db, id) => state(db, id).settledOverride === "settled";
  const inspect = (db, id, want) => {
    const t = state(db, id);
    const events = db
      .prepare(
        "SELECT command_id,occurred_at FROM orchestration_events WHERE stream_id=? AND event_type='thread.settled' AND command_id LIKE 'server:auto-settle:%' ORDER BY sequence",
      )
      .all(id);
    assert.equal(
      events.length,
      want === null ? 0 : 1,
      id + " spontaneous events",
    );
    if (want !== null) {
      assert.equal(t.settledOverride, "settled", id);
      assert(
        events[0].command_id.startsWith("server:auto-settle:" + id + ":"),
        id,
      );
      assert.equal(
        db
          .prepare(
            "SELECT status FROM orchestration_command_receipts WHERE command_id=? AND command_type='thread.auto-settle'",
          )
          .get(events[0].command_id).status,
        "accepted",
      );
      if (want === "clock")
        assert(
          Math.abs(
            Date.parse(t.settledAt) - Date.parse(events[0].occurred_at),
          ) < 1000,
        );
      else assert.equal(t.settledAt, want, id);
    }
    obs.push([id, t.settledOverride, want === null ? null : want]);
  };
  const settings = async (c, patch) => {
    const r = await firstFrame(c, "server.updateSettings", { patch });
    assert.equal(r._tag, "Success", JSON.stringify(r));
  };
  await withServer(binary, dir, async (db, _, c) => {
    for (const id of ["p", "q"]) {
      const cwd = path.join(dir, id);
      await mkdir(cwd);
      const r = await firstFrame(c, "projects.mutate", {
        type: "project.create",
        commandId: "project-" + id,
        projectId: id,
        title: id,
        workspaceRoot: cwd,
      });
      assert.equal(r._tag, "Success", JSON.stringify(r));
    }
    const scopes = db
      .prepare("SELECT scopes FROM auth_sessions LIMIT 1")
      .get().scopes;
    db.prepare("UPDATE auth_sessions SET scopes=?").run(
      '["orchestration:read"]',
    );
    for (const patch of [
      { sidebarAutoSettleAfterDays: 0 },
      { sidebarAutoSettleAfterDays: 91 },
      { sidebarAutoSettleAfterDays: false },
      { sidebarAutoSettleAfterDays: "NaN" },
      { sidebarAutoSettleAfterDays: "7" },
      { sidebarAutoSettleOnMerge: null },
      { sidebarAutoSettleKeepPullRequests: 1 },
      { sidebarAutoSettleAfterDays: 5 },
      { sidebarAutoSettleAfterDays: null },
    ]) {
      const reply = await firstFrame(c, "server.updateSettings", { patch });
      assert.equal(reply._tag, "Failure", JSON.stringify(reply));
      obs.push(["settings permission and wire validation", patch, reply]);
    }
    db.prepare("UPDATE auth_sessions SET scopes=?").run(scopes);
    // A second writer commits while the command waits for the SQLite write lock.
    const rpc = await connect(c);
    try {
      // Wait for connection bookkeeping before acquiring the independent writer lock.
      const ready = await rpc.call("server.probe", {});
      assert.equal(ready._tag, "Success");
      for (const change of [false, true]) {
        const id = "held-writer-" + change;
        seed(db, id);
        db.exec("BEGIN IMMEDIATE");
        const request = rpc.call("orchestration.dispatchCommand", {
          type: "thread.auto-settle",
          threadId: id,
          commandId: id,
          snapshotAt: old,
        });
        try {
          await delay(200);
          patch(
            db,
            id,
            change
              ? { pinnedAt: prior, updatedAt: prior }
              : { title: "edited under lock" },
          );
        } finally {
          db.exec("COMMIT");
        }
        const reply = await request;
        assert.equal(reply._tag, "Success", JSON.stringify(reply));
        const committed = state(db, id);
        obs.push([
          "planned before lock",
          id,
          committed.title,
          committed.pinnedAt,
          committed.settledOverride,
        ]);
      }
      seed(db, "lock-timeout");
      const dispatch = (cmd) =>
        rpc.call("orchestration.dispatchCommand", {
          threadId: "lock-timeout",
          ...cmd,
        });
      await dispatch({
        type: "thread.visit",
        commandId: "first-visit",
        visitedAt: old,
      });
      for (const cmd of [
        { type: "thread.visit", commandId: "no-change", visitedAt: old },
        {
          type: "thread.auto-settle",
          commandId: "stale-snapshot",
          snapshotAt: "2000-01-01T00:00:00Z",
        },
        {
          type: "thread.auto-settle",
          commandId: "write-timeout",
          snapshotAt: future,
        },
      ]) {
        db.exec("BEGIN IMMEDIATE");
        try {
          const failure = await dispatch(cmd);
          assert.equal(failure._tag, "Failure", JSON.stringify(failure));
          obs.push(["lock timeout", cmd.commandId, failure]);
        } finally {
          db.exec("COMMIT");
        }
        assert.equal(
          db
            .prepare(
              "SELECT count(*) AS n FROM orchestration_command_receipts WHERE command_id=?",
            )
            .get(cmd.commandId).n,
          0,
        );
      }
      assert.equal(
        (
          await dispatch({
            type: "thread.auto-settle",
            commandId: "write-timeout",
            snapshotAt: future,
          })
        )._tag,
        "Success",
      );
    } finally {
      rpc.close();
    }
    // Seed last, after the initial empty sweep. The next server starts with this data.
    await delay(250);
    for (const [id, fields] of Object.entries({
      stale: {},
      pinned: { pinnedAt: old },
      optout: { autoSettleDisabledAt: old },
      archived: { archivedAt: old },
      deleted: { deletedAt: old },
      active: { settledOverride: "active", unsettledAt: old },
      fresh: { createdAt: recent },
      timer: { snoozedUntil: future, snoozedAt: old },
      recentWake: { snoozedUntil: recent },
      oldWake: { lastSnoozeWakeAt: prior },
      other: { projectId: "q" },
      running: {},
      failed: { snoozedUntil: future, snoozedAt: old },
      guest: {
        guestShare: {
          id: "g",
          host: "host",
          createdAt: old,
          expiresAt: future,
          guestName: null,
          messages: [
            { id: "m", text: "hello", status: "pending", submittedAt: old },
          ],
        },
      },
      parent: { pinnedAt: old },
      orphan: {
        lineage: {
          rootThreadId: "missing",
          parentThreadId: "missing",
          relationshipToParent: "subagent",
        },
      },
      child: {
        lineage: {
          rootThreadId: "parent",
          parentThreadId: "parent",
          relationshipToParent: "subagent",
        },
      },
      merged: { pullRequests: [pr("merged")] },
      closed: { pullRequests: [pr("closed")] },
      open: { pullRequests: [pr("open")] },
      unknown: { pullRequests: [pr(null)] },
      lateLink: { pullRequests: [pr("merged", "manual", recent)] },
      dismissed: { pullRequests: [pr("open", "stack-dismissed")] },
      mixed: { pullRequests: [pr("merged"), { ...pr("open"), number: 2 }] },
      busy: {},
      managed: {},
      done: {},
      background: {},
      expired: { snoozedUntil: prior },
      linkWait: {},
      answered: {},
      holds: {},
      legacy: { branch: "topic", projectId: "p" },
      watch: {
        pullRequests: [
          {
            ...pr("open"),
            watch: {
              startedAt: old,
              headSha: null,
              failedChecks: [],
              passed: true,
              remarksThrough: old,
              remarkIds: [],
              conflicting: false,
              wakes: 0,
              checksPending: false,
            },
          },
        ],
      },
    }))
      seed(db, id, fields);
  });
  await withServer(
    binary,
    dir,
    async (db, _, c) => {
      await until(() => settled(db, "orphan"), "delegated child on startup");
      inspect(db, "orphan", "clock");
      inspect(db, "stale", null);
      seed(db, "child-finish", {
        creationSource: "mcp",
        lineage: {
          rootThreadId: "parent",
          parentThreadId: "parent",
          relationshipToParent: "subagent",
        },
      });
      const send = await firstFrame(c, "orchestration.dispatchCommand", {
        type: "message.dispatch",
        threadId: "child-finish",
        commandId: "dispatch-child",
        messageId: "m-child",
        createdBy: "user",
        creationSource: "web",
        text: "Finish the local fixture turn",
        attachments: [],
        dispatchMode: { type: "start_immediately" },
      });
      assert.equal(send._tag, "Success", JSON.stringify(send));
      await until(
        () => settled(db, "child-finish"),
        "immediate settlement after provider turn completion",
      );
      assert.equal(
        db
          .prepare(
            "SELECT status FROM orchestration_v2_projection_runs WHERE thread_id='child-finish'",
          )
          .get().status,
        "completed",
      );
      inspect(db, "child-finish", "clock");
      for (const [tid, status, at] of [
        ["running", "running", null],
        ["failed", "failed", prior],
        ["done", "completed", prior],
        ["background", "completed", prior],
      ]) {
        runRow(db, tid, "run-" + tid, 1, status, old, at);
        db.prepare(
          "UPDATE orchestration_v2_projection_runs SET requested_at=?,payload_json=json_set(payload_json,'$.requestedAt',?) WHERE thread_id=?",
        ).run(old, old, tid);
      }
      item(
        db,
        "background",
        "tool",
        1,
        "dynamic_tool",
        {
          status: "running",
          toolName: "exec",
          input: {},
          startedAt: old,
          updatedAt: old,
          completedAt: null,
        },
        "run-background",
      );
      db.prepare(
        "UPDATE orchestration_v2_projection_turn_items SET status='running' WHERE turn_item_id='tool'",
      ).run();
      for (const id of ["linkWait", "answered"]) {
        item(
          db,
          id,
          id,
          1,
          "link_request",
          {
            status: "waiting",
            reason: "link",
            linkStatus: "pending",
            startedAt: old,
            updatedAt: old,
            completedAt: null,
          },
          "old",
          "n",
        );
        db.prepare(
          "UPDATE orchestration_v2_projection_turn_items SET status='waiting',updated_at=? WHERE turn_item_id=?",
        ).run(old, id);
      }
      db.prepare(
        "INSERT INTO orchestration_v2_projection_messages(message_id,thread_id,role,streaming,created_at,updated_at,payload_json) VALUES('reply','answered','user',0,?,?,?)",
      ).run(
        prior,
        prior,
        JSON.stringify({
          id: "reply",
          threadId: "answered",
          runId: null,
          nodeId: null,
          role: "user",
          createdBy: "user",
          creationSource: "web",
          text: "reply",
          attachments: [],
          streaming: false,
          createdAt: prior,
          updatedAt: prior,
        }),
      );
      db.prepare(
        "INSERT INTO orchestration_v2_projection_runtime_requests(runtime_request_id,thread_id,node_id,kind,status,created_at,payload_json) VALUES('hold','holds','node','user_input','pending',?,'{}')",
      ).run(old);
      for (const [id, stop] of [
        ["busy", false],
        ["managed", true],
      ]) {
        const terminal = { threadId: id, terminalId: "shell" };
        assert.equal(
          (
            await firstFrame(c, "terminal.open", {
              ...terminal,
              cwd: dir,
              stopOnSettle: stop,
            })
          )._tag,
          "Success",
        );
        assert.equal(
          (
            await firstFrame(c, "terminal.write", {
              ...terminal,
              data: "echo ready > " + id + ".ready; sleep 90\r",
            })
          )._tag,
          "Success",
        );
        await until(
          () => existsSync(path.join(dir, id + ".ready")),
          "terminal subprocess " + id,
        );
      }
      await settings(c, {
        projectSettingsOverrides: { p: { sidebarAutoSettleAfterDays: 5 } },
      });
      const due = {
        stale: old,
        legacy: old,
        expired: prior,
        oldWake: prior,
        failed: prior,
        done: prior,
        closed: old,
        lateLink: old,
        dismissed: old,
        managed: old,
        answered: prior,
      };
      await until(
        () => Object.keys(due).every((id) => settled(db, id)),
        "project policy",
      );
      for (const [id, want] of Object.entries(due)) inspect(db, id, want);
      for (const id of [
        "open",
        "mixed",
        "unknown",
        "merged",
        "busy",
        "other",
        "pinned",
        "optout",
        "archived",
        "deleted",
        "active",
        "fresh",
        "timer",
        "recentWake",
        "guest",
        "running",
        "parent",
        "child",
        "holds",
        "linkWait",
        "watch",
        "background",
      ])
        inspect(db, id, null);
      await settings(c, { sidebarAutoSettleOnMerge: true });
      await until(
        () => settled(db, "merged"),
        "merged snapshot after settings change",
      );
      inspect(db, "merged", old);
      const siblings = Array.from({ length: 24 }, (_, i) => "sibling-" + i);
      for (const id of siblings)
        seed(db, id, { lineage: state(db, "child").lineage });
      assert.equal(
        (
          await firstFrame(c, "orchestration.dispatchCommand", {
            type: "thread.settle",
            commandId: "settle-parent",
            threadId: "parent",
          })
        )._tag,
        "Success",
      );
      await until(() => settled(db, "child"), "parent settlement resweep");
      inspect(db, "child", "clock");
      await until(
        () => siblings.every((id) => settled(db, id)),
        "all siblings after parent settlement",
      );
      for (const id of siblings) inspect(db, id, "clock");
      await settings(c, {
        sidebarAutoSettleKeepPullRequests: false,
        sidebarAutoSettleAfterDays: 12,
      });
      await until(
        () =>
          settled(db, "other") && settled(db, "mixed") && settled(db, "open"),
        "updated global policy",
      );
      for (const id of ["other", "mixed", "open"]) inspect(db, id, old);
      // Wait until follow-up sweeps drain before introducing data with no domain event.
      await delay(700);
      seed(db, "rollback");
      db.exec(
        "CREATE TRIGGER fail_auto_settle BEFORE INSERT ON orchestration_events WHEN NEW.stream_id='rollback' AND NEW.event_type='thread.settled' BEGIN SELECT RAISE(ABORT,'background failure'); END",
      );
      seed(db, "barrier");
      await settings(c, { sidebarAutoSettleAfterDays: 11 });
      await until(() => settled(db, "barrier"), "sweep after fault");
      await delay(500);
      inspect(db, "rollback", null);
      db.exec("DROP TRIGGER fail_auto_settle");
      seed(db, "periodic");
      await settings(c, { sidebarAutoSettleAfterDays: 11 });
      await delay(500);
      inspect(db, "periodic", null);
      const end = Date.now() + 75000;
      while (
        Date.now() < end &&
        !(settled(db, "periodic") && settled(db, "rollback"))
      )
        await delay(250);
      inspect(db, "periodic", old);
      inspect(db, "rollback", old);
      db.exec(
        "DELETE FROM orchestration_v2_projection_runtime_requests WHERE runtime_request_id='hold'",
      );
      db.exec(
        "DELETE FROM orchestration_v2_projection_runs WHERE run_id='run-running'",
      );
      seed(db, "restart");
    },
    env,
  );
  await withServer(binary, dir, async (db) => {
    await until(
      () => settled(db, "restart") && settled(db, "busy"),
      "restart sweep",
    );
    inspect(db, "restart", old);
    inspect(db, "periodic", old);
    inspect(db, "busy", old);
    await delay(700);
    seed(db, "external");
    const file = path.join(userdata, "settings.json");
    const saved = JSON.parse(await readFile(file, "utf8"));
    saved.sidebarAutoSettleAfterDays = 15;
    await writeFile(file, JSON.stringify(saved));
    await until(() => settled(db, "external"), "settings file watcher");
    inspect(db, "external", old);
    await delay(700);
    seed(db, "fallback-old", { projectId: "q", createdAt: tenDays });
    seed(db, "fallback-young", { projectId: "q", createdAt: twoDays });
    await writeFile(
      file,
      JSON.stringify({ ...saved, sidebarAutoSettleAfterDays: -1 }),
    );
    await until(
      () => settled(db, "fallback-old"),
      "default interval on invalid settings",
    );
    inspect(db, "fallback-old", tenDays);
    inspect(db, "fallback-young", null);
    await writeFile(
      file,
      JSON.stringify({ ...saved, sidebarAutoSettleAfterDays: 1.5 }),
    );
    await until(
      () => settled(db, "fallback-young"),
      "fractional interval after settings repair",
    );
    inspect(db, "fallback-young", twoDays);
  });
  return obs;
}
try {
  const results = await Promise.allSettled(
    bins.map(async (bin, i) => {
      try {
        return await exercise(bin, i);
      } catch (err) {
        throw new Error(path.basename(bin) + " automatic settlement", {
          cause: err,
        });
      }
    }),
  );
  for (const r of results) if (r.status === "rejected") throw r.reason;
  assert.deepEqual(results[0].value, results[1].value);
  console.log(
    results[0].value.length +
      " matching spontaneous settlement states, receipts and event counts",
  );
} finally {
  await rm(root, { recursive: true, force: true });
}
