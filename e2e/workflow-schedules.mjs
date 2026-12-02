// Drive the durable due times across restarts without waiting for real calendar days.
import assert from "node:assert/strict";
import { mkdir, mkdtemp, realpath, rm, symlink, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { withServer, until } from "./server-fixture.mjs";
const binaries = process.argv.slice(2).map((p) => resolve(p));
const root = await realpath(await mkdtemp(join(tmpdir(), "t3go-ticks-")));
const bin = join(root, "bin");
await mkdir(bin);
await symlink(process.execPath, join(bin, "node"));
const tz = "America/New_York";
const env = { PATH: bin + ":" + process.env.PATH, TZ: tz };
const late = "2025-01-01T00:00:00.000Z";
const recent = new Date(Date.now() - 30000).toISOString();
const source = `T3.workflow("ticks",{version:1,payload:T3.Tick,triggers:[T3.every("2 minutes"),T3.daily("9:07",{weekdays:[3,1]}),T3.daily("23:59")]},t=>Effect.succeed(t.scheduledAt));`;
const saved = new Map();
async function exercise(binary, dir, ref) {
  await mkdir(join(dir, "workflows"), { recursive: true });
  await mkdir(join(dir, "userdata"));
  await writeFile(join(dir, "workflows/ticks.mjs"), source);
  await writeFile(join(dir, "userdata/settings.json"), '{"workflowsEnabled":true}');
  const times = (db) =>
    db.prepare("SELECT trigger_id,next_at FROM workflow_triggers ORDER BY trigger_id").all();
  const runs = (db) =>
    db
      .prepare(
        "SELECT run_id,idempotency_key,status,result_json FROM workflow_runs ORDER BY idempotency_key",
      )
      .all();
  const record = (key, value) =>
    ref ? saved.set(key, value) : assert.deepEqual(value, saved.get(key), key);
  async function serve(fn) {
    await withServer(
      binary,
      dir,
      async (db) => {
        try {
          await fn(db);
        } catch (error) {
          console.error(binary, times(db), runs(db));
          throw error;
        }
      },
      env,
    );
  }
  const old = "ticks/daily:9:07:3,1,1";
  await serve(async (db) => {
    await until(() => times(db).length === 3, "initial schedules");
    record(
      "definitions",
      times(db).map((t) => t.trigger_id),
    );
    assert.equal(runs(db).length, 0);
    for (const row of times(db)) {
      const next = new Date(row.next_at);
      assert.ok(next > Date.now());
      if (row.trigger_id.includes("every:"))
        assert.ok(next - Date.now() > 96000 && next - Date.now() <= 120000);
      else
        record(
          row.trigger_id,
          next.toLocaleString("en-US", {
            timeZone: tz,
            hour: "2-digit",
            minute: "2-digit",
            hourCycle: "h23",
            weekday: "short",
          }),
        );
    }
    db.prepare(
      "UPDATE workflow_triggers SET trigger_id=?,next_at=? WHERE trigger_id='ticks/daily:09:07:1,3'",
    ).run(old, recent);
    db.prepare("UPDATE workflow_triggers SET next_at=? WHERE trigger_id!=?").run(late, old);
    db.exec("INSERT INTO workflow_triggers VALUES('ticks/removed','2020')");
  });
  await serve(async (db) => {
    await until(
      () => runs(db).filter((r) => r.status === "completed").length === 2,
      "one overdue interval and one recent daily",
    );
    const rows = runs(db);
    assert.deepEqual(rows.map((r) => JSON.parse(r.result_json)).sort(), [late, recent].sort());
    record("runs", rows);
    record(
      "retained ids",
      times(db).map((t) => t.trigger_id),
    );
    assert.equal(times(db).length, 3);
    await until(() => times(db).every((t) => Date.parse(t.next_at) > Date.now()), "next deadlines");
    db.prepare("UPDATE workflow_triggers SET next_at=? WHERE trigger_id='ticks/every:120000'").run(
      late,
    );
  });
  await serve(async (db) => {
    await until(
      () =>
        times(db).some(
          (t) => t.trigger_id.includes("every:") && Date.parse(t.next_at) > Date.now(),
        ),
      "replay",
    );
    record("idempotent replay", runs(db));
    const tick = "2025-02-01T00:00:00.000Z";
    db.prepare("UPDATE workflow_triggers SET next_at=? WHERE trigger_id='ticks/every:120000'").run(
      tick,
    );
    await until(
      () =>
        runs(db).some((row) => row.status === "completed" && JSON.parse(row.result_json) === tick),
      "live periodic sweep",
    );
    record("live sweep", runs(db));
  });
  await writeFile(join(dir, "workflows/ticks.mjs"), source.replace('T3.every("2 minutes"),', ""));
  await serve(async (db) => {
    await until(() => times(db).length === 2, "removed interval");
    record(
      "remaining",
      times(db).map((t) => t.trigger_id),
    );
  });
}
try {
  for (const [index, binary] of binaries.entries())
    await exercise(binary, join(root, String(index)), index === 0);
  console.log(saved.size + " durable schedule comparisons matched");
} finally {
  await rm(root, { recursive: true, force: true });
}
