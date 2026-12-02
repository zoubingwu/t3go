import assert from "node:assert/strict";
import { mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { firstFrame, withServer } from "./server-fixture.mjs";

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
