// Compare native upgrades against the migration runner from the pinned, installed source checkout.
import assert from "node:assert/strict";
import { execFile, spawn } from "node:child_process";
import { createRequire } from "node:module";
import { access, copyFile, mkdir, mkdtemp, rm, writeFile } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { DatabaseSync } from "node:sqlite";
import { once } from "node:events";
import net from "node:net";
import { setTimeout as delay } from "node:timers/promises";
import { promisify } from "node:util";
import { pathToFileURL } from "node:url";

const [binary, source, release] = process.argv.slice(2).map((p) => path.resolve(p));
const server = path.join(source, "apps/server");
const require = createRequire(path.join(server, "package.json"));
const dep = (name) => import(pathToFileURL(require.resolve(name)));
const [E, Sqlite, NodeServices, Ref, { runMigrations }] = await Promise.all([
  dep("effect/Effect"),
  import(pathToFileURL(path.join(source, "packages/shared/src/nodeSqliteClient.ts"))),
  dep("@effect/platform-node/NodeServices"),
  dep("effect/References"),
  import(pathToFileURL(path.join(server, "src/persistence/Migrations.ts"))),
]);
const run = promisify(execFile);
const root = await mkdtemp(path.join(os.tmpdir(), "t3go-migration-"));
const env = { ...process.env, HOME: root, T3CODE_TELEMETRY_ENABLED: "false", DO_NOT_TRACK: "1" };
function official(db, through = 119) {
  return E.runPromise(
    runMigrations({ toMigrationInclusive: through }).pipe(
      E.provide(Sqlite.layer({ filename: db })),
      E.provide(NodeServices.layer),
      E.provideService(Ref.MinimumLogLevel, "None"),
    ),
  );
}
function use(file, f) {
  const db = new DatabaseSync(file);
  try {
    return f(db);
  } finally {
    db.close();
  }
}
function state(file) {
  return use(file, (db) => ({
    schema: db
      .prepare("SELECT name,type,sql FROM sqlite_schema ORDER BY name")
      .all()
      .map((row) => [row.name, row.type, row.sql?.trimEnd()]),
    messages: db
      .prepare(
        "SELECT message_id,search_text FROM orchestration_v2_projection_messages ORDER BY message_id",
      )
      .all(),
    searchHits: db
      .prepare("SELECT count(*) n FROM sqlite_schema WHERE name='orchestration_v2_message_search'")
      .get().n
      ? db
          .prepare(
            "SELECT count(*) AS n FROM orchestration_v2_message_search WHERE orchestration_v2_message_search MATCH 'Hello'",
          )
          .get().n
      : null,
    ledger: db
      .prepare("SELECT migration_id,name FROM effect_sql_migrations ORDER BY migration_id")
      .all(),
    sentinel: db.prepare("SELECT id,value FROM local_fixture ORDER BY id").all(),
    projects: db
      .prepare(
        "SELECT project_id,has_custom_title,tracked_folders_json FROM projection_projects ORDER BY project_id",
      )
      .all(),
    items: db
      .prepare(
        "SELECT turn_item_id,inline_work_output FROM orchestration_v2_projection_turn_items ORDER BY turn_item_id",
      )
      .all(),
    perRun: db
      .prepare(
        "SELECT * FROM orchestration_v2_projection_turn_item_counts ORDER BY thread_id,run_key",
      )
      .all(),
    perThread: db
      .prepare("SELECT * FROM orchestration_v2_projection_thread_item_counts ORDER BY thread_id")
      .all(),
    integrity: db.prepare("PRAGMA integrity_check").all(),
  }));
}
async function cli(base) {
  // This offline command opens the same store as serve without starting provider workers.
  try {
    await run(binary, ["project", "remove", "missing-project", "--base-dir", base], {
      cwd: root,
      env,
      timeout: 30000,
    });
    throw Error("unexpected project match");
  } catch (error) {
    if (error.code !== 1) throw error;
    return error.stderr;
  }
}
async function serveCheck(executable, base, refuse = false) {
  const sock = net.createServer().listen(0, "127.0.0.1");
  await once(sock, "listening");
  const port = sock.address().port;
  await new Promise((r) => sock.close(r));
  const child = spawn(
    executable,
    ["serve", "--base-dir", base, "--host", "127.0.0.1", "--port", String(port)],
    { cwd: root, env: { ...env, T3CODE_HOME: base }, stdio: "ignore" },
  );
  const stopped = once(child, "exit");
  try {
    for (let i = 0; i < 240; i++) {
      if (child.exitCode !== null) {
        assert.ok(refuse, "server exited during migration");
        assert.equal(child.exitCode, 78);
        return;
      }
      const res = await fetch("http://127.0.0.1:" + port + "/.well-known/t3/environment").catch(
        () => null,
      );
      if (res?.ok) {
        assert.ok(!refuse, "server should respect previous owner");
        return (await res.json()).databaseMigration;
      }
      await delay(50);
    }
    assert.fail("server readiness timed out");
  } finally {
    if (child.exitCode === null && child.signalCode === null) child.kill("SIGTERM");
    await stopped;
  }
}
const missing = /no active project found/;
function sql(file, statement) {
  return use(file, (db) => db.exec(statement));
}
async function prepare(id, tag) {
  const base = path.join(root, tag),
    dir = path.join(base, "userdata");
  await mkdir(dir, { recursive: true });
  const db = path.join(dir, "statev2.sqlite");
  await official(db, id);
  sql(
    db,
    `
 CREATE TABLE local_fixture(id INTEGER PRIMARY KEY,value BLOB);
 INSERT INTO local_fixture VALUES(77,x'00ff7c');
 INSERT INTO projection_projects(project_id,title,workspace_root,scripts_json,created_at,updated_at)
 VALUES ('p','old title','/tmp/project','[]','2026-01-01','2026-01-01');
 INSERT INTO orchestration_events(event_id, aggregate_kind,stream_id,stream_version,event_type,occurred_at,actor_kind,payload_json,metadata_json)
 VALUES('e','project','p',1,'project.meta-updated','2026-01-01','client','{"title":"new title"}','{}');
 INSERT INTO orchestration_v2_projection_turn_items(turn_item_id,thread_id,run_id,ordinal,type,status,updated_at,payload_json)
 VALUES ('one','t',NULL,1,'dynamic_tool','completed','2026-01-01','{"htmlRender":{}}'),
 ('two','t',NULL,2,'command','completed','2026-01-01','{}');`,
  );
  return { base, db };
}
function assertState(actual, expected) {
  // Identify a single schema difference instead of printing a whole database on failure.
  assert.deepEqual(
    actual.schema.map((r) => r[0]),
    expected.schema.map((r) => r[0]),
  );
  expected.schema.forEach((r, i) => assert.deepEqual(actual.schema[i], r, r[0]));
  const { schema: a, ...left } = actual,
    { schema: b, ...right } = expected;
  assert.deepEqual(left, right);
}
function oldDatabase(file, head) {
  return head === 0 ? use(file, () => {}) : official(file, head);
}
function legacyState(file) {
  return use(file, (d) => ({
    schema: d
      .prepare("SELECT name,type,sql FROM sqlite_schema ORDER BY name")
      .all()
      .map((r) => [r.name, r.type, r.sql?.trimEnd()]),
    ledger: d
      .prepare("SELECT migration_id,name FROM effect_sql_migrations ORDER BY migration_id")
      .all(),
    events: d.prepare("SELECT * FROM orchestration_events ORDER BY sequence").all(),
    v1: d.prepare("SELECT thread_id,settled_at FROM projection_threads ORDER BY thread_id").all(),
    v2: d
      .prepare(
        "SELECT thread_id,payload_json FROM orchestration_v2_projection_threads ORDER BY thread_id",
      )
      .all(),
    pulls: d.prepare("SELECT * FROM projection_thread_pull_requests ORDER BY thread_id").all(),
    integrity: d.prepare("PRAGMA integrity_check").all(),
  }));
}
const oldCreated = "2026-04-01T00:00:00.000Z",
  finished = "2026-06-10T01:00:00.000Z",
  sweepAt = "2026-09-04T13:33:00.000Z";
function seedSettlements(file) {
  use(file, (d) => {
    const thread = d.prepare(
      "INSERT INTO projection_threads(thread_id,project_id,title,created_at,updated_at,settled_override,settled_at) VALUES(?,'p','test',?,?,'settled',?)",
    );
    const projection = d.prepare(
      "INSERT INTO orchestration_v2_projection_threads(thread_id,project_id,title,default_provider,runtime_mode,interaction_mode,created_at,updated_at,payload_json) VALUES(?,'p','test','codex','full-access','default',?,?,?)",
    );
    const event = d.prepare(
      "INSERT INTO orchestration_events (event_id,aggregate_kind,stream_id,stream_version,event_type,occurred_at,actor_kind,payload_json,metadata_json,application_event_version) VALUES(?,'thread',?,?,?,?,'client',?,?,?)",
    );
    let seq = 0;
    function add(id, kind, at, obj, ver = 1, version = "0.0.36") {
      seq++;
      event.run(
        "evt-" + seq,
        id,
        seq,
        kind,
        at,
        JSON.stringify(obj),
        JSON.stringify({ origin: { appVersion: version } }),
        ver,
      );
    }
    d.exec("BEGIN");
    for (let i = 0; i < 12; i++) {
      const id = "sweep-" + i;
      const obj = {
        threadId: id,
        createdAt: oldCreated,
        updatedAt: sweepAt,
        settledOverride: "settled",
        settledAt: sweepAt,
      };
      thread.run(id, oldCreated, sweepAt, sweepAt);
      projection.run(id, oldCreated, sweepAt, JSON.stringify(obj));
      add(id, "thread.created", oldCreated, { threadId: id });
      if (i === 0) {
        for (let n = 0; n < 502; n++)
          add(id, "thread.turn-start-requested", oldCreated, { createdAt: oldCreated });
        add(id, "thread.session-set", oldCreated, {
          session: { status: "running", activeTurnId: "a", updatedAt: oldCreated },
        });
        add(id, "thread.message-sent", finished, {
          turnId: "a",
          createdAt: oldCreated,
          updatedAt: finished,
          role: "assistant",
          streaming: true,
        });
        add(id, "thread.session-set", finished, {
          session: { status: "ready", activeTurnId: null, updatedAt: finished },
        });
        add(id, "thread.session-set", sweepAt, {
          session: { status: "stopped", activeTurnId: null, updatedAt: sweepAt },
        });
      }
      add(id, "thread.settled", sweepAt, obj, 1, i === 11 ? "0.0.99" : "0.0.36");
      add(id, "thread.updated", sweepAt, obj, 2);
    }
    d.exec("COMMIT");
  });
}
function seedPulls(file, projected) {
  use(file, (d) => {
    const insert = d.prepare(
      projected
        ? "INSERT INTO orchestration_v2_projection_threads(thread_id,project_id,title,default_provider,runtime_mode,interaction_mode,created_at,updated_at,payload_json) VALUES(?,'p','test','codex','full-access','default',?,?,?)"
        : "INSERT INTO projection_threads(thread_id,project_id,title,created_at,updated_at,linked_pull_request_json) VALUES(?,'p','test',?,?,?)",
    );
    const urls = [
      "https://github.com/TEAM/REPO/pull/42",
      "http://forge.example:3000/T/Repo/pulls/42",
      "https://dev.azure.com/Org/Project/_git/Repo/pullrequest/42",
      "https://acme.visualstudio.com/Project/_git/Repo/pullrequest/42",
      "https://unrelated.net/link",
    ];
    const event = projected
      ? d.prepare(
          "INSERT INTO orchestration_events(event_id,aggregate_kind,stream_id,stream_version,event_type,occurred_at,actor_kind,payload_json,metadata_json,application_event_version) VALUES(?,'thread',?,0,'thread.updated',?,'server',?,'{}',2)",
        )
      : null;
    d.exec("BEGIN");
    for (let i = 0; i < (projected ? 505 : urls.length); i++) {
      const id = "pull-" + i,
        linkedPullRequest = {
          projectId: "p",
          url: urls[i % urls.length],
          repository: "Old/Repo",
          number: 42,
        };
      const payload = JSON.stringify(
        projected ? { linkedPullRequest, updatedAt: finished } : linkedPullRequest,
      );
      insert.run(id, oldCreated, finished, payload);
      event?.run("e-" + id, id, finished, payload);
    }
    d.exec("COMMIT");
  });
}
async function allLedgerHeads() {
  const sourceFile = path.join(root, "canonical.sqlite"),
    expectedFile = path.join(root, "expected.sqlite");
  use(sourceFile, () => {});
  await official(expectedFile);
  const expected = legacyState(expectedFile);
  // Advance one upstream database and close it before copying each checkpoint.
  for (let id = 0; id <= 119; id++) {
    if (id > 0) await official(sourceFile, id);
    const base = path.join(root, "ledger-head-" + id),
      dir = path.join(base, "userdata");
    await mkdir(dir, { recursive: true });
    const dest = path.join(dir, "statev2.sqlite");
    await copyFile(sourceFile, dest);
    try {
      assert.match(await cli(base), missing);
      assertState(legacyState(dest), expected);
    } catch (cause) {
      throw new Error("database started at migration " + id, { cause });
    } finally {
      await rm(base, { recursive: true, force: true });
    }
  }
}
async function earlyUpgrades() {
  for (const head of [0, 1, 5, 16, 22, 30, 49, 52, 53, 54, 55, 63, 65]) {
    const base = path.join(root, "early-" + head),
      dir = path.join(base, "userdata");
    await mkdir(dir, { recursive: true });
    const db = path.join(dir, "statev2.sqlite"),
      ref = path.join(root, "early-ref-" + head + ".sqlite");
    await oldDatabase(db, head);
    if (head >= 5)
      sql(
        db,
        `INSERT INTO projection_projects(project_id,title,workspace_root,scripts_json,created_at,updated_at,deleted_at)
   VALUES ('legacy','Old project','/tmp/project','[{"name":"测试","command":"echo hello"}]','2026-01-01','2026-03-01','2026-03-02')`,
      );
    if (head === 54)
      use(db, (d) =>
        d
          .prepare("UPDATE projection_projects SET scripts_json=? WHERE project_id='legacy'")
          .run(
            String.raw`[{"s":"\u003c\/\u2028\ud83d\udce7\ud800","z":2e3,"2":4,"1":3,"a":1,"s2":"\u000b","a":2}]`,
          ),
      );
    if (head === 49 || head === 63) seedPulls(db, head === 63);
    if (head === 65) seedSettlements(db);
    await copyFile(db, ref);
    await official(ref);
    assert.match(await cli(base), missing);
    const actual = legacyState(db);
    assertState(actual, legacyState(ref));
    if (head === 65) {
      assert.equal(actual.v1.find((t) => t.thread_id === "sweep-0").settled_at, finished);
      assert.equal(actual.v1.find((t) => t.thread_id === "sweep-11").settled_at, sweepAt);
    }
  }
}
async function previews() {
  for (const preview of [53, 54]) {
    const base = path.join(root, "preview-" + preview),
      dir = path.join(base, "userdata");
    await mkdir(dir, { recursive: true });
    const db = path.join(dir, "statev2.sqlite"),
      ref = path.join(root, "preview-ref-" + preview + ".sqlite");
    // Keep preview 54's follow-up migration as well. It used 55 for today's 56.
    await official(db, preview === 53 ? 55 : 56);
    if (preview === 53) sql(db, "DROP TABLE pull_request_files_viewed");
    sql(db, "ALTER TABLE projection_threads DROP COLUMN auto_settle_disabled_at");
    sql(
      db,
      `DELETE FROM effect_sql_migrations WHERE migration_id BETWEEN ${preview} AND 54;
   UPDATE effect_sql_migrations SET migration_id=${preview} WHERE migration_id=55;
   UPDATE effect_sql_migrations SET migration_id=55 WHERE migration_id=56;`,
    );
    await copyFile(db, ref);
    await official(ref);
    assert.match(await cli(base), missing);
    assertState(legacyState(db), legacyState(ref));
  }
  const base = path.join(root, "unknown-preview"),
    dir = path.join(base, "userdata");
  await mkdir(dir, { recursive: true });
  const db = path.join(dir, "statev2.sqlite");
  await official(db, 55);
  sql(db, "UPDATE effect_sql_migrations SET name='OrchestrationV2' WHERE migration_id=53");
  assert.match(await cli(base), /Cannot upgrade V2 preview with unexpected later migrations/);
  await assert.rejects(official(db));
}
async function snapshotImport() {
  const { initializeV2Database } = await import(
    pathToFileURL(path.join(server, "src/persistence/initializeV2Database.ts"))
  );
  const runCopy = (dest) =>
    E.runPromise(initializeV2Database(dest).pipe(E.provide(NodeServices.layer)));
  for (const [name, run] of [
    ["official", null],
    ["go", cli],
  ]) {
    const base = path.join(root, "snapshot-" + name),
      dir = path.join(base, "userdata");
    await mkdir(dir, { recursive: true });
    const sourceFile = path.join(dir, "state.sqlite"),
      db = path.join(dir, "statev2.sqlite");
    const runStore = async () => {
      if (run) {
        assert.match(await run(base), missing);
      } else {
        await runCopy(db);
        await official(db);
      }
    };
    await official(sourceFile, 54);
    const old = new DatabaseSync(sourceFile);
    try {
      old.exec(`PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0;
    CREATE TABLE retained_message(text TEXT);INSERT INTO retained_message VALUES('committed');
    BEGIN; INSERT INTO retained_message VALUES('uncommitted');`);
      const liveDir = path.join(dir, ".v2-import-" + process.pid + "-abc123");
      const deadDir = path.join(dir, ".v2-import-2147483647-abc123");
      await mkdir(liveDir);
      await mkdir(deadDir);
      await runStore();
      assert.deepEqual(
        use(db, (d) =>
          d
            .prepare("SELECT text FROM retained_message")
            .all()
            .map((r) => r.text),
        ),
        ["committed"],
      );
      assert.equal(
        use(db, (d) => d.prepare("PRAGMA auto_vacuum").get().auto_vacuum),
        2,
      );
      await access(liveDir);
      await assert.rejects(access(deadDir), { code: "ENOENT" });
      assert.equal(
        old.prepare("SELECT max(migration_id) AS n FROM effect_sql_migrations").get().n,
        54,
      );
      old.exec("COMMIT");
      await runStore();
      assert.equal(
        use(db, (d) => d.prepare("SELECT count(*) AS n FROM retained_message").get().n),
        1,
      );
      assert.equal(old.prepare("SELECT count(*) AS n FROM retained_message").get().n, 2);
    } finally {
      old.close();
    }
  }
  const base = path.join(root, "bad-snapshot"),
    dir = path.join(base, "userdata");
  await mkdir(dir, { recursive: true });
  const bad = path.join(dir, "state.sqlite"),
    dest = path.join(dir, "statev2.sqlite");
  await writeFile(bad, "not SQLite");
  await assert.rejects(runCopy(dest));
  await assert.rejects(access(dest), { code: "ENOENT" });
  assert.match(await cli(base), /Could not copy the V1 database/);
  await assert.rejects(access(dest), { code: "ENOENT" });
}
async function invalidProject() {
  const base = path.join(root, "bad-project"),
    dir = path.join(base, "userdata");
  await mkdir(dir, { recursive: true });
  const db = path.join(dir, "statev2.sqlite"),
    ref = path.join(root, "bad-project-ref.sqlite");
  await official(db, 54);
  sql(
    db,
    `INSERT INTO projection_projects(project_id,title,workspace_root,scripts_json,created_at,updated_at) VALUES
 ('a','valid','/tmp/a','[]','2026-01-01','2026-01-01'),('b','invalid','/tmp/b','{','2026-01-01','2026-01-01')`,
  );
  await copyFile(db, ref);
  assert.match(await cli(base), /55_OrchestrationV2/);
  await assert.rejects(official(ref));
  for (const file of [db, ref]) {
    use(file, (d) => {
      assert.equal(
        d.prepare("SELECT max(migration_id) AS n FROM effect_sql_migrations").get().n,
        54,
      );
      assert.equal(
        d
          .prepare("SELECT count(*) AS n FROM sqlite_schema WHERE name='orchestration_v2_events'")
          .get().n,
        0,
      );
      assert.equal(d.prepare("SELECT count(*) AS n FROM orchestration_events").get().n, 0);
    });
    sql(file, "UPDATE projection_projects SET scripts_json='[]' WHERE project_id='b'");
  }
  assert.match(await cli(base), missing);
  await official(ref);
  assertState(legacyState(db), legacyState(ref));
}
async function invalidLink() {
  const base = path.join(root, "bad-link"),
    dir = path.join(base, "userdata");
  await mkdir(dir, { recursive: true });
  const db = path.join(dir, "statev2.sqlite"),
    ref = path.join(root, "bad-link-ref.sqlite");
  await official(db, 63);
  seedPulls(db, true);
  sql(
    db,
    "UPDATE orchestration_events SET payload_json=json_remove(payload_json,'$.linkedPullRequest.projectId') WHERE event_id='e-pull-504'",
  );
  await copyFile(db, ref);
  assert.match(await cli(base), /64_CanonicalizeThreadPullRequestLinks/);
  await assert.rejects(official(ref));
  for (const f of [db, ref]) {
    use(f, (d) => {
      assert.equal(
        d.prepare("SELECT max(migration_id) AS n FROM effect_sql_migrations").get().n,
        63,
      );
      assert.equal(
        d
          .prepare(
            "SELECT count(*) AS n FROM orchestration_v2_projection_threads WHERE json_type(payload_json,'$.pullRequests') IS NOT NULL",
          )
          .get().n,
        0,
      );
    });
  }
}
try {
  await allLedgerHeads();
  await earlyUpgrades();
  await previews();
  await snapshotImport();
  await invalidLink();
  await invalidProject();
  for (const head of [66, 70, 73, 80, 81, 86, 89, 94, 103, 118, 119]) {
    const { base, db } = await prepare(head, "from-" + head);
    if (head === 70)
      sql(db, "ALTER TABLE peer_environment_links ADD COLUMN fenced INTEGER NOT NULL DEFAULT 0");
    if (head === 73)
      sql(
        db,
        "DROP TRIGGER orchestration_v2_message_search_insert; DROP TRIGGER orchestration_v2_message_search_update; DROP TRIGGER orchestration_v2_message_search_delete; DROP TABLE orchestration_v2_message_search",
      );
    if (head <= 80)
      use(db, (d) => {
        const insert = d.prepare(`INSERT INTO orchestration_v2_projection_messages
     (message_id,thread_id,role,streaming,created_at,updated_at,payload_json) VALUES (?,'t','assistant',0,'2026-01-01','2026-01-01',?)`);
        const link =
          "[Assistant quote](t3-citation://v1/e/t/m?text=Hello+%E4%B8%96%E7%95%8C&start=0&end=5&prefix=&suffix=&comment=review)";
        const inputs = [
          link,
          link.replace("end=5", "end=0"),
          link.replace("text=Hello", "text=semi;Hello"),
          link.replace("text=Hello", "text=100%Hello"),
          link.replace("prefix=", "text=duplicate&prefix="),
          link + " [a&#91;b&#93;](README.md)",
        ];
        d.exec("BEGIN");
        for (let i = 0; i < 505; i++)
          insert.run(
            "m" + String(i).padStart(3, "0"),
            JSON.stringify({ text: inputs[i % inputs.length] }),
          );
        d.exec("COMMIT");
      });
    if (head === 86)
      sql(
        db,
        "ALTER TABLE projection_projects ADD COLUMN has_custom_title INTEGER NOT NULL DEFAULT 0",
      );
    if (head === 89)
      sql(db, "ALTER TABLE auth_pairing_links ADD COLUMN requested_client_json TEXT");
    if (head === 103)
      sql(
        db,
        "ALTER TABLE projection_projects ADD COLUMN tracked_folders_json TEXT NOT NULL DEFAULT '[]'",
      );
    const reference = path.join(root, "official-" + head + ".sqlite");
    await copyFile(db, reference);
    await official(reference);
    assert.match(await cli(base), missing);
    assertState(state(db), state(reference));
    if (head === 81) {
      const result = state(db);
      assert.equal(result.projects[0].has_custom_title, 1);
      assert.equal(result.items[0].inline_work_output, 1);
      assert.equal(result.perThread[0].item_count, 2);
      assert.match(await cli(base), missing);
      assertState(state(db), result);
    }
  }
  const { base, db } = await prepare(117, "interrupted");
  sql(db, "ALTER TABLE workflow_runs ADD COLUMN subject_json TEXT");
  const ref = path.join(root, "failed.sqlite");
  await copyFile(db, ref);
  assert.match(await cli(base), /119_WorkflowRunSubject/);
  await assert.rejects(official(ref));
  for (const file of [db, ref]) {
    use(file, (d) => {
      assert.equal(
        d.prepare("SELECT max(migration_id) AS head FROM effect_sql_migrations").get().head,
        118,
      );
      assert.equal(
        d
          .prepare(
            "SELECT count(*) AS n FROM pragma_table_info('workflow_runs') WHERE name IN ('subject_kind','subject_key','subject_url')",
          )
          .get().n,
        0,
      );
    });
    sql(file, "ALTER TABLE workflow_runs DROP COLUMN subject_json");
  }
  assert.match(await cli(base), missing);
  await official(ref);
  assertState(state(db), state(ref));
  for (const [tag, corrupt] of [
    ["gap", "DELETE FROM effect_sql_migrations WHERE migration_id=82"],
    ["collision", "UPDATE effect_sql_migrations SET name='OtherBuild' WHERE migration_id=84"],
  ]) {
    const { db, base } = await prepare(119, tag);
    sql(db, corrupt);
    const before = state(db);
    assert.match(await cli(base), /would skip required schema migrations/);
    await assert.rejects(official(db));
    assertState(state(db), before);
  }
  for (const [name, executable] of [
    ["official", release],
    ["go", binary],
  ]) {
    const { base, db } = await prepare(118, "live-" + name);
    const marker = path.join(base, "userdata/server-runtime.json");
    const record = {
      pid: process.pid,
      version: 1,
      startedAt: new Date().toISOString(),
      origin: "http://127.0.0.1:1",
      port: 1,
    };
    await writeFile(marker, JSON.stringify(record));
    await serveCheck(executable, base, true);
    assert.equal(
      use(db, (d) => d.prepare("SELECT max(migration_id) AS n FROM effect_sql_migrations").get().n),
      118,
    );
    // Same live PID now belongs to a process started after this old record.
    await writeFile(marker, JSON.stringify({ ...record, startedAt: "2000-01-01T00:00:00.000Z" }));
    assert.equal(await serveCheck(executable, base), 119);
    sql(
      db,
      "ANALYZE local_fixture; INSERT INTO effect_sql_migrations(migration_id,name) VALUES(120,'FutureBuild')",
    );
    assert.equal(await serveCheck(executable, base), 120);
    assert.equal(
      use(
        db,
        (d) =>
          d.prepare("SELECT count(*) AS n FROM sqlite_stat1 WHERE tbl='local_fixture'").get().n,
      ),
      0,
    );
  }
  console.log(
    "Historical upgrades matched official schema, ledger, backfills, checkpoint rollback, retry and divergent-history rejection.",
  );
} finally {
  await rm(root, { recursive: true, force: true });
}
