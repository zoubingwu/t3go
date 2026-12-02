import assert from "node:assert/strict";
import { mkdtemp, rm, writeFile } from "node:fs/promises";
import { join } from "node:path";
import { tmpdir } from "node:os";
import {
  connect,
  firstFrame,
  normalizeMissingTableStage,
  until,
  withServer,
} from "./server-fixture.mjs";

const [official, native] = process.argv.slice(2);
const list = "scheduledTasks.subscribe",
  remove = "scheduledTasks.delete",
  rotate = "scheduledTasks.rotateWebhookToken";
const hook = "task:事件/!a",
  clock = "2026-01-01T00:00:00.000Z";

function seed(db) {
  const add =
    db.prepare(`INSERT INTO scheduled_tasks (task_id,title,prompt,enabled,schedule_json,
    project_id,workspace_strategy_json,model_selection_json,runtime_mode,interaction_mode,created_by,
    creation_source,created_at,updated_at,last_run_status,run_count,webhook_token,webhook_secret)
    VALUES (?, 'Build','Start job',0,?,'project','{"type":"root"}','{"instanceId":"codex","model":"gpt-5.4"}',
    'full-access','default','user','web',?,?,'never',0,?,?)`);
  add.run(
    hook,
    '{"type":"webhook","signature":null}',
    clock,
    clock,
    "old-token",
    "secret",
  );
  add.run(
    "interval",
    '{"type":"interval","everyMs":3600000}',
    clock,
    clock,
    null,
    null,
  );
  add.run(
    "newest",
    '{"type":"once","runAt":"2033-04-03T12:00:00.000Z"}',
    clock.replace("01-01", "01-02"),
    clock,
    null,
    null,
  );
  db.prepare(
    `INSERT INTO scheduled_task_webhook_deliveries VALUES ('d',?,?,'POST','','{}','',0,0,'accepted',0,'[]',NULL,NULL)`,
  ).run(hook, clock);
  db.prepare(
    `INSERT INTO scheduled_task_webhook_pending VALUES ('d',?,'k',32503680000000,'pending','{}','{}','[]')`,
  ).run(hook);
  db.prepare(
    `INSERT INTO scheduled_task_webhook_replay_keys (task_id,replay_key,delivery_id,expires_at) VALUES (?,'k','d',32503680000000)`,
  ).run(hook);
}

const toggle = "scheduledTasks.setEnabled";

async function checkToggles(db, frame, result) {
  const id = "interval";
  const set = (enabled) => frame(toggle, { id, enabled });
  const prepare = db.prepare(
    "UPDATE scheduled_tasks SET schedule_json=?,enabled=0,next_run_at=NULL,updated_at=? WHERE task_id=?",
  );
  for (const [i, schedule] of [
    { type: "interval", everyMs: 5 },
    { type: "interval", everyMs: 7200000 },
    { type: "once", runAt: "2033-12-31T23:12:13.12345+07:00" },
    { type: "once", runAt: "2020-12-31T13:15Z" },
    { type: "fixed_time", timeOfDay: "9:17", weekdays: [2, 4] },
    { type: "webhook", signature: null },
  ].entries()) {
    prepare.run(JSON.stringify(schedule), clock, id);
    const before = await set(false);
    assert.equal(before.value.task.updatedAt, clock);
    const reply = await set(true);
    if (i === 3) {
      assert.equal(reply._tag, "Failure");
      result["past-once"] = reply;
      continue;
    }
    assert.equal(reply._tag, "Success", JSON.stringify(reply));
    const task = reply.value.task;
    const stored = db
      .prepare(
        "SELECT enabled,next_run_at,updated_at FROM scheduled_tasks WHERE task_id=?",
      )
      .get(id);
    assert.equal(stored.enabled, 1);
    assert.equal(stored.next_run_at, task.nextRunAt);
    assert.equal(stored.updated_at, task.updatedAt);
    assert.deepEqual(await set(true), reply);
    const { updatedAt, nextRunAt, ...stable } = task;
    const next =
      schedule.type === "interval"
        ? Date.parse(nextRunAt) - Date.parse(updatedAt)
        : nextRunAt;
    result["enabled-" + i] = { ...stable, next };
    const off = await set(false);
    assert.equal(off.value.task.enabled, false);
    assert.equal(off.value.task.nextRunAt, null);
  }
  prepare.run('{"type":"interval","everyMs":3600000}', clock, id);
  for (const [i, input] of [
    { id, enabled: null },
    { id },
    { id, enabled: "true" },
    { id: "missing", enabled: true },
    {},
  ].entries())
    result["toggle-invalid-" + i] = await frame(toggle, input);
}

async function run(binary) {
  const home = await mkdtemp(join(tmpdir(), "t3-tasks-"));
  const result = {};
  try {
    await withServer(
      binary,
      home,
      async (db, _, client) => {
        const frame = (m, p = {}) => firstFrame(client, m, p);
        result.empty = await frame(list);
        seed(db);
        result.sorted = await frame(list);
        assert.ok(result.sorted.tasks, JSON.stringify(result.sorted));
        assert.deepEqual(
          result.sorted.tasks.map((t) => t.id),
          ["newest", "interval", hook],
        );
        const secrets = join(home, "userdata", "secrets");
        await writeFile(
          join(secrets, "cloud-relay-url.bin"),
          "https://relay.example///",
        );
        const config = (tunnelName) =>
          writeFile(
            join(secrets, "cloud-endpoint-runtime-config.bin"),
            JSON.stringify({
              providerKind: "manual",
              connectorToken: "opaque",
              tunnelName,
            }),
          );
        await config("tunnel-not-a-key");
        result.badBase = (await frame(list)).tasks.at(-1).webhook;
        await config("tunnel-0123456789abcdef");
        result.relay = (await frame(list)).tasks.at(-1).webhook;
        for (const method of [remove, rotate]) {
          for (const [i, input] of [
            { id: "" },
            {},
            { id: 42 },
            { id: "missing" },
          ].entries())
            result[method + i] = await frame(method, input);
        }
        await checkToggles(db, frame, result);
        result.ordinary = await frame(rotate, { id: "interval" });
        const read = await connect(client);
        try {
          const stream = read.stream(list, {});
          await until(() => stream.list[0], "task snapshot");
          const reply = await frame(rotate, { id: hook });
          assert.equal(reply._tag, "Success", JSON.stringify(reply));
          const row = db
            .prepare(
              "SELECT webhook_token,updated_at FROM scheduled_tasks WHERE task_id=?",
            )
            .get(hook);
          assert.match(row.webhook_token, /^[\w-]{43}$/);
          assert.notEqual(row.updated_at, clock);
          const rotated = reply.value.task;
          assert.ok(rotated.webhook.path.endsWith("/" + row.webhook_token));
          assert.equal(rotated.updatedAt, row.updated_at);
          await until(
            () =>
              stream.list.some(
                (it) => it.tasks.at(-1)?.updatedAt === row.updated_at,
              ),
            "rotation notification",
          );
          assert.deepEqual(stream.list.at(-1).tasks.at(-1), rotated);
          const { webhook, updatedAt, ...stable } = rotated;
          result.rotated = {
            ...stable,
            hasSecret: webhook.hasSecret,
            path: webhook.path.replace(row.webhook_token, "TOKEN"),
            url: webhook.url?.replace(row.webhook_token, "TOKEN"),
          };
          db.exec(
            "CREATE TRIGGER prevent_task_delete BEFORE DELETE ON scheduled_tasks BEGIN SELECT RAISE(ABORT,'task is busy'); END",
          );
          result.rollback = await frame(remove, { id: hook });
          assert.equal(
            db
              .prepare(
                "SELECT COUNT(*) AS n FROM scheduled_task_webhook_deliveries WHERE task_id=?",
              )
              .get(hook).n,
            1,
          );
          db.exec("DROP TRIGGER prevent_task_delete");
          result.deleted = await frame(remove, { id: hook });
          await until(
            () => stream.list.some((it) => it.tasks.length === 2),
            "delete notification",
          );
          result.afterDelete = stream.list.at(-1);
          for (const name of ["deliveries", "pending", "replay_keys"])
            assert.equal(
              db
                .prepare(
                  "SELECT COUNT(*) AS n FROM scheduled_task_webhook_" +
                    name +
                    " WHERE task_id=?",
                )
                .get(hook).n,
              0,
            );
          result.again = await frame(remove, { id: hook });
          stream.stop();
          const slow = read.stream(list, {}, false);
          await until(() => slow.list.length, "manual subscription");
          await frame(remove, { id: "nonexistent" });
          await frame(remove, { id: "nonexistent" });
          assert.equal(slow.chunks(), 1);
          slow.ack();
          result.manualAck = await until(() => slow.list[1], "queued snapshot");
          slow.stop();
        } finally {
          read.close();
        }
        const scopes = db
          .prepare("SELECT scopes FROM auth_sessions LIMIT 1")
          .get().scopes;
        db.exec(`UPDATE auth_sessions SET scopes='["orchestration:read"]'`);
        result.deniedToggle = await frame(toggle, {
          id: "interval",
          enabled: true,
        });
        for (const m of [remove, rotate])
          result["denied-" + m] = await frame(m, { id: "interval" });
        db.exec(`UPDATE auth_sessions SET scopes='["orchestration:operate"]'`);
        result.deniedRead = await frame(list);
        db.prepare("UPDATE auth_sessions SET scopes=?").run(scopes);
        db.exec(
          "UPDATE scheduled_tasks SET schedule_json='[' WHERE task_id='interval'",
        );
        result.corruptGet = await frame(rotate, { id: "interval" });
        result.corruptList = await frame(list);
        db.exec(
          `UPDATE scheduled_tasks SET schedule_json='{"type":"interval","everyMs":3600000}' WHERE task_id='interval'`,
        );
        db.exec("ALTER TABLE scheduled_tasks RENAME TO hidden_tasks");
        try {
          result.brokenList = await frame(list);
          result.brokenGet = await frame(rotate, { id: "interval" });
        } finally {
          db.exec("ALTER TABLE hidden_tasks RENAME TO scheduled_tasks");
        }
      },
      { TZ: "Asia/Shanghai" },
    );
    await withServer(
      binary,
      home,
      async (_, __, client) =>
        (result.restarted = await firstFrame(client, list, {})),
      { TZ: "UTC" },
    );
    return result;
  } finally {
    await rm(home, { recursive: true, force: true });
  }
}
const want = await run(official),
  got = await run(native);
for (const label of ["brokenList", "brokenGet"]) {
  normalizeMissingTableStage(want[label]);
  normalizeMissingTableStage(got[label]);
}
for (const key in want) assert.deepEqual(got[key], want[key], key);
console.log(
  Object.keys(want).length + " scheduled task RPC comparisons matched.",
);
