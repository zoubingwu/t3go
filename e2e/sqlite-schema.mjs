// Compare the current database contract and switch both servers on the same project.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdtemp, mkdir, rm } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { DatabaseSync } from "node:sqlite";
import { firstFrame, withServer } from "./server-fixture.mjs";

const [official, go] = process.argv.slice(2);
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
