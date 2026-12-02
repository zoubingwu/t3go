import assert from "node:assert/strict";
import { mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { peerProvider } from "./peer-mcp-checks.mjs";
import { firstFrame, withServer, until } from "./server-fixture.mjs";

const [official, native] = process.argv.slice(2);
const base = {
  title: "Review work",
  prompt: "Check changes",
  enabled: false,
  schedule: { type: "interval", everyMs: 3600000 },
  projectId: "missing-project",
  workspaceStrategy: { type: "root" },
  modelSelection: { instanceId: "codex", model: "local" },
  runtimeMode: "full-access",
  interactionMode: "default",
};
const future = "2099-03-04T06:00:00.000Z",
  started = "2020-01-01T00:00:00.000Z";

async function recovery(binary) {
  const home = await mkdtemp(join(tmpdir(), "t3-task-recovery-"));
  try {
    const ids = ["paused", "interval", "once", "broken", "untouched", "spent"];
    await withServer(binary, home, async (db, _, client) => {
      for (const id of ids) {
        const schedule = ["once", "spent"].includes(id)
          ? {
              type: "once",
              runAt: id === "spent" ? "2019-01-01T00:00:00.000Z" : future,
            }
          : base.schedule;
        const reply = await firstFrame(client, "scheduledTasks.upsert", {
          ...base,
          id,
          schedule,
        });
        assert.equal(reply._tag, "Success", JSON.stringify(reply));
      }
      db.prepare(
        "UPDATE scheduled_tasks SET last_run_status='running',last_run_at=?,updated_at=?,run_count=3,next_run_at=? WHERE task_id<>'untouched'",
      ).run(started, started, future);
      db.exec(
        "UPDATE scheduled_tasks SET enabled=1 WHERE task_id IN ('interval','once','spent')",
      );
      db.exec(
        "UPDATE scheduled_tasks SET schedule_json='{' WHERE task_id='broken'",
      );
    });
    let previous;
    for (let n = 0; n < 2; n++) {
      const rows = await withServer(binary, home, async (db) => {
        const result = db
          .prepare(
            "SELECT task_id id,last_run_at started,last_run_status status,last_run_error error,run_count count,next_run_at due,updated_at updated FROM scheduled_tasks ORDER BY task_id",
          )
          .all();
        for (const row of result) {
          if (row.id === "untouched") {
            assert.equal(row.status, "never");
            delete row.updated;
          } else {
            assert.equal(row.status, "failed");
            assert.equal(row.count, 4);
            assert.equal(row.started, started);
            if (row.id === "interval") {
              assert.equal(
                Date.parse(row.due) - Date.parse(row.updated),
                3600000,
              );
              row.due = "next interval";
            } else
              assert.equal(
                row.due,
                ["once", "broken"].includes(row.id) ? future : null,
              );
            assert.notEqual(row.updated, started);
          }
        }
        return result;
      });
      if (previous) assert.deepEqual(rows, previous, "second restart");
      previous = rows;
    }
    return previous.map(({ updated, ...row }) => row);
  } finally {
    await rm(home, { recursive: true, force: true });
  }
}
assert.deepEqual(await recovery(native), await recovery(official));
console.log(
  "Scheduled task restart recovery matched for six tasks over two restarts.",
);

async function manual(binary) {
  const home = await mkdtemp(join(tmpdir(), "t3-task-manual-"));
  try {
    const env = await peerProvider(home);
    return await withServer(
      binary,
      home,
      async (db, _, client) => {
        const rpc = (m, p) => firstFrame(client, m, p);
        const run = (id) => rpc("scheduledTasks.runNow", { id });
        const save = async (id, changes = {}) => {
          const reply = await rpc("scheduledTasks.upsert", {
            ...base,
            id,
            ...changes,
          });
          assert.equal(reply._tag, "Success", JSON.stringify(reply));
          return reply.value.task;
        };
        const results = {};
        results.missing = await run("missing");
        await save("no-project");
        const failed = await run("no-project");
        assert.equal(
          failed.value?.task.lastRunStatus,
          "failed",
          JSON.stringify(failed),
        );
        results.unknownProject = failed.value.task.lastRunError.replace(
          String(Date.parse(failed.value.task.lastRunAt)),
          "TIME",
        );
        assert.equal(failed.value.task.runCount, 1);
        await save("hook", { schedule: { type: "webhook" } });
        results.hook = await run("hook");
        const {
          value: { projectId },
        } = await rpc("projects.ensureScratch", {});
        await save("fresh", {
          threadMode: "fresh_session",
          projectId,
          schedule: { type: "once", runAt: future },
          enabled: true,
        });
        const fired = await run("fresh");
        const task = fired.value?.task;
        assert.ok(task?.threadId, JSON.stringify(fired));
        assert.equal(task.lastRunStatus, "succeeded");
        assert.equal(task.nextRunAt, future);
        const getMsg = (at) =>
          db
            .prepare(
              "SELECT payload_json FROM orchestration_v2_projection_messages WHERE message_id=?",
            )
            .get("scheduled-task-message:fresh:" + Date.parse(at) + ":manual");
        const first = JSON.parse(getMsg(task.lastRunAt).payload_json);
        results.first = [
          first.text,
          first.scheduledTaskId,
          first.createdBy,
          first.creationSource,
          first.threadId === task.threadId,
        ];
        const second = (await run("fresh")).value.task;
        assert.equal(second.threadId, task.threadId);
        assert.equal(second.runCount, 2);
        const next = JSON.parse(getMsg(second.lastRunAt).payload_json);
        const queued = JSON.parse(
          db
            .prepare(
              "SELECT payload_json FROM orchestration_v2_projection_runs WHERE run_id=?",
            )
            .get(next.runId).payload_json,
        );
        results.second = [
          next.text,
          next.scheduledTaskId,
          next.createdBy,
          next.creationSource,
          queued.freshContext,
          queued.status,
        ];
        await save("archived", { projectId, threadId: task.threadId });
        db.prepare(
          "UPDATE orchestration_v2_projection_threads SET archived_at=?,payload_json=json_set(payload_json,'$.archivedAt',?) WHERE thread_id=?",
        ).run(started, started, task.threadId);
        const archived = (await run("archived")).value.task;
        results.archived = archived.lastRunError.replace(
          task.threadId,
          "THREAD",
        );
        db.prepare("UPDATE auth_sessions SET scopes=?").run(
          JSON.stringify(["orchestration:read"]),
        );
        results.denied = await run("fresh");
        return results;
      },
      env,
    );
  } finally {
    await rm(home, { recursive: true, force: true });
  }
}
const wantManual = await manual(official);
assert.equal(wantManual.first[1], "fresh");
const gotManual = await manual(native);
assert.deepEqual(gotManual, wantManual);
console.log(
  "Manual scheduled runs matched for new threads, queued fresh sessions and dispatch failures.",
);
