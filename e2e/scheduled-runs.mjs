import assert from "node:assert/strict";
import { mkdtemp, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { outsideCall } from "./mcp-transport.mjs";
import { peerProvider, mcpClient } from "./peer-mcp-checks.mjs";
import { firstFrame, withServer, until, connect } from "./server-fixture.mjs";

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
        await save("busy-lock");
        const live = await connect(client);
        try {
          db.exec("BEGIN IMMEDIATE");
          const calls = [
            live.call("scheduledTasks.runNow", { id: "busy-lock" }),
            live.call("scheduledTasks.runNow", { id: "busy-lock" }),
          ];
          let rejected;
          try {
            rejected = await Promise.race(calls);
          } finally {
            db.exec("ROLLBACK");
          }
          const both = await Promise.all(calls);
          assert.equal(rejected._tag, "Failure", JSON.stringify(both));
          assert.equal(both.filter((x) => x._tag === "Success").length, 1);
          results.concurrent = rejected;
        } finally {
          live.close();
        }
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
        const cancelled = await rpc("orchestration.dispatchCommand", {
          type: "queued-run.cancel",
          commandId: "cancel-scheduled",
          threadId: task.threadId,
          runId: queued.id,
        });
        assert.equal(cancelled._tag, "Success", JSON.stringify(cancelled));
        const outcome = await until(
          () =>
            db
              .prepare(
                "SELECT last_run_error,run_count FROM scheduled_tasks WHERE task_id='fresh' AND last_run_status='failed'",
              )
              .get(),
          "cancelled scheduled run outcome",
        );
        assert.equal(outcome.last_run_error, "The run was cancelled.");
        results.cancelled = [outcome.last_run_error, outcome.run_count];
        await save("mcp-run", { projectId });
        const full = await mcpClient(client, "full-access");
        const called = await outsideCall(
          client.base,
          full,
          "run_scheduled_task_now",
          { taskId: "mcp-run" },
        );
        const result = called.structuredContent;
        assert.equal(
          result?.lastRunStatus,
          "succeeded",
          JSON.stringify(called),
        );
        assert.equal(result.taskId, "mcp-run");
        assert.equal(result.runCount, 1);
        assert.notEqual(result.threadId, task.threadId);
        assert.ok(
          result.link.includes(encodeURIComponent(result.threadId)),
          result.link,
        );
        assert.deepEqual(JSON.parse(called.content[0].text), result);
        results.mcp = [
          result.taskId,
          result.lastRunStatus,
          result.lastRunError,
          result.nextRunAt,
          result.runCount,
        ];
        await save("binding-write-failed", {
          projectId,
          threadMode: "fresh_session",
        });
        db.exec(`CREATE TRIGGER refuse_schedule_binding BEFORE UPDATE OF thread_id ON scheduled_tasks
          WHEN new.task_id='binding-write-failed' BEGIN SELECT RAISE(ABORT,'binding write failed'); END`);
        const accepted = await run("binding-write-failed");
        assert.equal(
          accepted.value.task.lastRunStatus,
          "succeeded",
          JSON.stringify(accepted),
        );
        assert.equal(accepted.value.task.threadId, null);
        db.exec("DROP TRIGGER refuse_schedule_binding");
        results.bindingWriteFailed = [
          accepted.value.task.runCount,
          accepted.value.task.lastRunError,
        ];
        await save("vanished", { projectId });
        const race = await connect(client);
        try {
          db.exec("BEGIN IMMEDIATE");
          const runs = [
            race.call("scheduledTasks.runNow", { id: "vanished" }),
            race.call("scheduledTasks.runNow", { id: "vanished" }),
          ];
          try {
            const refused = await Promise.race(runs);
            assert.equal(refused._tag, "Failure");
            db.prepare("DELETE FROM scheduled_tasks WHERE task_id=?").run(
              "vanished",
            );
            db.exec("COMMIT");
          } catch (error) {
            db.exec("ROLLBACK");
            throw error;
          }
          results.deleteDuringRun = (await Promise.all(runs))
            .map((r) => r.cause[0].error.message)
            .sort();
          assert.equal(
            db
              .prepare(
                "SELECT COUNT(*) AS n FROM orchestration_v2_projection_messages WHERE json_extract(payload_json,'$.scheduledTaskId')='vanished'",
              )
              .get().n,
            0,
          );
        } finally {
          race.close();
        }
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

async function automatic(binary) {
  const home = await mkdtemp(join(tmpdir(), "t3-task-due-"));
  try {
    const env = await peerProvider(home);
    return await withServer(
      binary,
      home,
      async (db, _, client) => {
        const rpc = (m, p) => firstFrame(client, m, p);
        const save = async (id, changes = {}) => {
          const r = await rpc("scheduledTasks.upsert", {
            ...base,
            id,
            ...changes,
          });
          assert.equal(r._tag, "Success", JSON.stringify(r));
          return r.value.task;
        };
        const inspect = (id) =>
          db
            .prepare(
              "SELECT run_count count,last_run_status status,last_run_at started,last_run_error error,next_run_at due,updated_at updated FROM scheduled_tasks WHERE task_id=?",
            )
            .get(id);
        const due = (id, at) =>
          db
            .prepare("UPDATE scheduled_tasks SET next_run_at=? WHERE task_id=?")
            .run(at, id);
        const {
          value: { projectId },
        } = await rpc("projects.ensureScratch", {});
        await save("late", {
          enabled: true,
          schedule: { type: "fixed_time", timeOfDay: "12:12" },
        });
        await save("clock", { enabled: true });
        await save("paused", {});
        await save("busy", {
          enabled: true,
          projectId,
          threadMode: "continue",
        });
        const observer = await connect(client);
        try {
          const updates = observer.stream("scheduledTasks.subscribe", {});
          await until(
            () => updates.list.length,
            "initial scheduled task subscription",
          );
          const run = () => rpc("scheduledTasks.runNow", { id: "busy" });
          const first = await run();
          assert.equal(
            first.value?.task.lastRunStatus,
            "succeeded",
            JSON.stringify(first),
          );
          const queued = await run();
          const queuedMessage =
            "scheduled-task-message:busy:" +
            Date.parse(queued.value.task.lastRunAt) +
            ":manual";
          const { run_id } = db
            .prepare(
              "SELECT run_id FROM orchestration_v2_projection_messages WHERE message_id=?",
            )
            .get(queuedMessage);
          const old = new Date(Date.now() - 3600000).toISOString();
          for (const id of ["late", "clock", "busy", "paused"]) due(id, old);
          const at = new Date(Date.now() + 1500).toISOString();
          await save("timed", {
            enabled: true,
            projectId,
            schedule: { type: "once", runAt: at },
          });
          const done = await until(() => {
            const r = inspect("timed");
            return r?.status === "succeeded" && r;
          }, "automatic scheduled thread");
          assert.equal(done.due, null);
          const msg = JSON.parse(
            db
              .prepare(
                "SELECT payload_json FROM orchestration_v2_projection_messages WHERE message_id=?",
              )
              .get(
                "scheduled-task-message:timed:" +
                  Date.parse(done.started) +
                  ":scheduled",
              ).payload_json,
          );
          assert.equal(msg.scheduledTaskId, "timed");
          await until(
            () =>
              inspect("late").error &&
              inspect("clock").count &&
              inspect("busy").due !== old,
            "reschedule due tasks",
          );
          const states = {};
          for (const id of ["late", "clock", "busy", "paused"]) {
            const r = inspect(id);
            states[id] = [
              r.status,
              r.count,
              r.error?.replace(String(Date.parse(r.started)), "TIME") ?? null,
              r.due === old,
            ];
          }
          assert.equal(states.busy[1], 2);
          assert.equal(states.paused[1], 0);
          db.prepare(
            "UPDATE orchestration_v2_projection_runs SET payload_json=json_set(payload_json,'$.queueHeld',json('true')) WHERE run_id=?",
          ).run(run_id);
          due("busy", old);
          await save("wake", {});
          await until(
            () => inspect("busy").status === "failed",
            "held occurrence",
          );
          states.held = inspect("busy").error;
          await writeFile(env.T3GO_FIXTURE_GATE, "done");
          await until(
            () => !inspect("timed"),
            "completed one-time task removed",
          );
          states.once = [msg.scheduledTaskId, msg.text, done.count];
          await until(
            () =>
              updates.list.some(({ tasks }) =>
                tasks.some(
                  (t) => t.id === "timed" && t.lastRunStatus === "succeeded",
                ),
              ),
            "automatic run update through RPC subscription",
          );
          await until(
            () => updates.list.at(-1)?.tasks.every((t) => t.id !== "timed"),
            "completed single run removed from subscription",
          );
          states.subscription = true;
          return states;
        } finally {
          observer.close();
        }
      },
      env,
    );
  } finally {
    await rm(home, { recursive: true, force: true });
  }
}
const wantAuto = await automatic(official);
assert.deepEqual(await automatic(native), wantAuto);
console.log(
  "Automatic dispatch, missed schedules, queued and held occurrences, and one-time cleanup matched.",
);
