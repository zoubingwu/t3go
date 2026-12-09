// Compare the current database contract and switch both servers on the same project.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { cp, mkdtemp, mkdir, rm } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { DatabaseSync } from "node:sqlite";
import { firstFrame, withServer } from "./server-fixture.mjs";

const [official, go, previous] = process.argv.slice(2);
const root = await mkdtemp(path.join(os.tmpdir(), "t3-schema-"));
const dbPath = (dir) => path.join(dir, "userdata/statev2.sqlite");
const openCLI = (binary, dir) =>
  execFileSync(binary, ["auth", "pairing", "list", "--base-dir", dir, "--json"], {
    env: {
      ...process.env,
      HOME: dir,
      T3CODE_HOME: dir,
      DO_NOT_TRACK: "1",
      T3CODE_TELEMETRY_ENABLED: "false",
    },
    encoding: "utf8",
    stdio: ["ignore", "pipe", "pipe"],
  });
function schema(db) {
  return {
    objects: db
      .prepare(
        "SELECT name,type,tbl_name,rtrim(sql,char(9)||char(10)||char(13)||' ') AS ddl FROM sqlite_schema ORDER BY name",
      )
      .all(),
    history: db
      .prepare("SELECT migration_id,name FROM effect_sql_migrations ORDER BY migration_id")
      .all(),
    projections: db
      .prepare(
        "SELECT projection_name,schema_version,last_sequence FROM orchestration_v2_projection_metadata ORDER BY projection_name",
      )
      .all(),
    vacuum: db.prepare("PRAGMA auto_vacuum").get().auto_vacuum,
    integrity: db.prepare("PRAGMA integrity_check").all(),
  };
}

try {
  let reference;
  for (const [i, [first, second]] of [
    [official, go],
    [go, official],
  ].entries()) {
    const dir = path.join(root, String(i));
    await mkdir(dir);
    assert.deepEqual(JSON.parse(openCLI(first, dir)), []);
    const db = new DatabaseSync(dbPath(dir));
    try {
      const snapshot = schema(db);
      if (reference) assert.deepEqual(snapshot, reference);
      else reference = snapshot;
    } finally {
      db.close();
    }
    const cmd = {
      type: "project.create",
      projectId: "shared",
      commandId: "create",
      title: "Original",
      workspaceRoot: dir,
    };
    await withServer(first, dir, async (_db, _http, auth) => {
      assert.equal((await firstFrame(auth, "projects.mutate", cmd))._tag, "Success");
    });
    await withServer(second, dir, async (db, _http, auth) => {
      assert.equal(
        db.prepare("SELECT title FROM projection_projects WHERE project_id='shared'").get().title,
        "Original",
      );
      assert.equal(
        (
          await firstFrame(auth, "projects.mutate", {
            type: "project.update",
            projectId: "shared",
            commandId: "rename",
            title: "Renamed",
          })
        )._tag,
        "Success",
      );
    });
    await withServer(first, dir, async (db) => {
      assert.equal(
        db.prepare("SELECT title FROM projection_projects WHERE project_id='shared'").get().title,
        "Renamed",
      );
      assert.equal(
        db
          .prepare(
            "SELECT count(*) AS n FROM orchestration_events WHERE command_id IN ('create','rename')",
          )
          .get().n,
        2,
      );
    });
  }
  if (previous) {
    const seed = path.join(root, "previous");
    await mkdir(seed);
    openCLI(previous, seed);
    const db = new DatabaseSync(dbPath(seed));
    const data = "a".repeat(128);
    const image = { type: "image", mimeType: "image/png", data };
    const item = { type: "dynamic_tool", output: { content: [image], nested: image } };
    try {
      assert.equal(db.prepare("SELECT MAX(migration_id) AS head FROM effect_sql_migrations").get().head, 119);
      db.prepare("INSERT INTO orchestration_v2_projection_turn_items(turn_item_id,thread_id,ordinal,type,status,updated_at,payload_json) VALUES ('tool','thread',1,'dynamic_tool','completed','now',?)").run(JSON.stringify(item));
      db.prepare("INSERT INTO orchestration_v2_projection_messages(message_id,thread_id,role,streaming,created_at,updated_at,payload_json) VALUES ('message','thread','user',0,'now','now',?)").run(JSON.stringify({text:"retained message"}));
    } finally {
      db.close();
    }
    const upgrades = [];
    for (const [index, binary] of [official, go].entries()) {
      const dir = path.join(root, "upgrade-" + index);
      await cp(seed, dir, { recursive: true });
      openCLI(binary, dir);
      openCLI(binary, dir);
      const db = new DatabaseSync(dbPath(dir));
      try {
        const payload = JSON.parse(db.prepare("SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE turn_item_id='tool'").get().payload_json);
        assert.equal(payload.output.content[0].data, data);
        assert.deepEqual(payload.output.nested, {type:"image", mimeType:"image/png", sizeBytes:96});
        const hits = db.prepare("SELECT rowid FROM orchestration_v2_message_search WHERE orchestration_v2_message_search MATCH 'retained'").all();
        assert.equal(hits.length, 1);
        upgrades.push({ schema: schema(db), payload, hits });
      } finally {
        db.close();
      }
    }
    assert.deepEqual(upgrades[0], upgrades[1]);
  }
  const old = path.join(root, "older");
  await mkdir(path.join(old, "userdata"), { recursive: true });
  const db = new DatabaseSync(dbPath(old));
  try {
    db.exec(
      "CREATE TABLE effect_sql_migrations(migration_id INTEGER PRIMARY KEY,name TEXT); INSERT INTO effect_sql_migrations VALUES(1,'OrchestrationEvents'); CREATE TABLE existing(value TEXT); INSERT INTO existing VALUES('keep')",
    );
    assert.throws(() => openCLI(go, old), /requires the T3 Code 0\.1\.13 schema/);
    assert.equal(db.prepare("SELECT value FROM existing").get().value, "keep");
    assert.equal(db.prepare("SELECT count(*) AS n FROM effect_sql_migrations").get().n, 1);
  } finally {
    db.close();
  }
  console.log(
    "Matched " +
      reference.objects.length +
      " SQLite objects, initial projection state and the official ledger. Both servers reopened and updated each other's project.",
  );
} finally {
  await rm(root, { recursive: true, force: true });
}
